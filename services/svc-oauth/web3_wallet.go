package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/sha3"
	"gorm.io/gorm"
)

const web3ChallengeTTL = 5 * time.Minute

var evmAddrRE = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)

// ── Pure-Go secp256k1 ECDSA Recovery (EIP-191 & EIP-4361 SIWE) ──────

var (
	secpP, _     = new(big.Int).SetString("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEFFFFFC2F", 16)
	secpN, _     = new(big.Int).SetString("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141", 16)
	secpHalfN    = new(big.Int).Rsh(secpN, 1)
	secpGx, _    = new(big.Int).SetString("79BE667EF9DCBBAC55A06295CE870B07029BFCDB2DCE28D959F2815B16F81798", 16)
	secpGy, _    = new(big.Int).SetString("483ADA7726A3C4655DA4FBFC0E1108A8FD17B448A68554199C47D08FFB10D4B8", 16)
	secpB        = big.NewInt(7)
	secpSqrtExp  = new(big.Int).Rsh(new(big.Int).Add(secpP, big.NewInt(1)), 2) // (P + 1) / 4
)

type secpPoint struct {
	x, y *big.Int
}

func secpIsOnCurve(x, y *big.Int) bool {
	if x == nil || y == nil || x.Sign() < 0 || x.Cmp(secpP) >= 0 || y.Sign() < 0 || y.Cmp(secpP) >= 0 {
		return false
	}
	lhs := new(big.Int).Mul(y, y)
	lhs.Mod(lhs, secpP)
	rhs := new(big.Int).Exp(x, big.NewInt(3), secpP)
	rhs.Add(rhs, secpB)
	rhs.Mod(rhs, secpP)
	return lhs.Cmp(rhs) == 0
}

func secpAdd(p1, p2 secpPoint) secpPoint {
	if p1.x == nil {
		return p2
	}
	if p2.x == nil {
		return p1
	}
	if p1.x.Cmp(p2.x) == 0 {
		if p1.y.Cmp(p2.y) != 0 || p1.y.Sign() == 0 {
			return secpPoint{} // point at infinity
		}
		return secpDouble(p1)
	}
	dy := new(big.Int).Sub(p2.y, p1.y)
	dy.Mod(dy, secpP)
	dx := new(big.Int).Sub(p2.x, p1.x)
	dx.Mod(dx, secpP)
	dxInv := new(big.Int).ModInverse(dx, secpP)
	if dxInv == nil {
		return secpPoint{}
	}
	slope := new(big.Int).Mul(dy, dxInv)
	slope.Mod(slope, secpP)

	x3 := new(big.Int).Mul(slope, slope)
	x3.Sub(x3, p1.x)
	x3.Sub(x3, p2.x)
	x3.Mod(x3, secpP)

	y3 := new(big.Int).Sub(p1.x, x3)
	y3.Mul(y3, slope)
	y3.Sub(y3, p1.y)
	y3.Mod(y3, secpP)
	return secpPoint{x: x3, y: y3}
}

func secpDouble(p secpPoint) secpPoint {
	if p.x == nil || p.y.Sign() == 0 {
		return secpPoint{}
	}
	num := new(big.Int).Mul(p.x, p.x)
	num.Mul(num, big.NewInt(3))
	num.Mod(num, secpP)

	den := new(big.Int).Mul(p.y, big.NewInt(2))
	den.Mod(den, secpP)
	denInv := new(big.Int).ModInverse(den, secpP)
	if denInv == nil {
		return secpPoint{}
	}
	slope := new(big.Int).Mul(num, denInv)
	slope.Mod(slope, secpP)

	x3 := new(big.Int).Mul(slope, slope)
	x3.Sub(x3, new(big.Int).Mul(p.x, big.NewInt(2)))
	x3.Mod(x3, secpP)

	y3 := new(big.Int).Sub(p.x, x3)
	y3.Mul(y3, slope)
	y3.Sub(y3, p.y)
	y3.Mod(y3, secpP)
	return secpPoint{x: x3, y: y3}
}

func secpScalarMult(p secpPoint, k *big.Int) secpPoint {
	if p.x == nil || k.Sign() <= 0 {
		return secpPoint{}
	}
	res := secpPoint{}
	addend := p
	for i := 0; i < k.BitLen(); i++ {
		if k.Bit(i) == 1 {
			res = secpAdd(res, addend)
		}
		addend = secpDouble(addend)
	}
	return res
}

func keccak256(data ...[]byte) []byte {
	h := sha3.NewLegacyKeccak256()
	for _, b := range data {
		_, _ = h.Write(b)
	}
	return h.Sum(nil)
}

func eip191PersonalHash(message []byte) []byte {
	prefix := fmt.Sprintf("\x19Ethereum Signed Message:\n%d", len(message))
	return keccak256([]byte(prefix), message)
}

// eip55Checksum formats a 20-byte or 0x40-hex Ethereum address per EIP-55.
func eip55Checksum(addr string) (string, error) {
	trimmed := strings.TrimSpace(addr)
	if !evmAddrRE.MatchString(trimmed) {
		return "", errors.New("invalid EVM 0x address")
	}
	lowerHex := strings.ToLower(trimmed[2:])
	hashHex := hex.EncodeToString(keccak256([]byte(lowerHex)))
	var out strings.Builder
	out.WriteString("0x")
	for i := 0; i < 40; i++ {
		ch := lowerHex[i]
		if ch >= 'a' && ch <= 'f' && hashHex[i] >= '8' {
			out.WriteByte(ch - ('a' - 'A'))
		} else {
			out.WriteByte(ch)
		}
	}
	return out.String(), nil
}

// recoverEVMPersonalSignAddress verifies a 65-byte Ethereum personal_sign signature and returns lowercase 0x address.
func recoverEVMPersonalSignAddress(message []byte, sigHex string) (string, error) {
	cleanSig := strings.TrimPrefix(strings.TrimSpace(sigHex), "0x")
	cleanSig = strings.TrimPrefix(cleanSig, "0X")
	sig, err := hex.DecodeString(cleanSig)
	if err != nil || len(sig) != 65 {
		return "", errors.New("invalid 65-byte EVM signature hex")
	}

	r := new(big.Int).SetBytes(sig[0:32])
	s := new(big.Int).SetBytes(sig[32:64])
	v := int(sig[64])
	if v >= 27 {
		v -= 27
	}
	if v < 0 || v > 3 {
		return "", errors.New("invalid recovery id v")
	}
	// EIP-2 anti-malleability: 0 < r < N and 0 < s <= N/2
	if r.Sign() <= 0 || r.Cmp(secpN) >= 0 || s.Sign() <= 0 || s.Cmp(secpHalfN) > 0 {
		return "", errors.New("signature r/s out of EIP-2 bounds")
	}

	rx := new(big.Int).Set(r)
	if v >= 2 {
		rx.Add(rx, secpN)
	}
	if rx.Cmp(secpP) >= 0 {
		return "", errors.New("invalid R.x coordinate")
	}
	ySq := new(big.Int).Exp(rx, big.NewInt(3), secpP)
	ySq.Add(ySq, secpB)
	ySq.Mod(ySq, secpP)
	ry := new(big.Int).Exp(ySq, secpSqrtExp, secpP)
	if !secpIsOnCurve(rx, ry) {
		return "", errors.New("R is not on secp256k1 curve")
	}
	if ry.Bit(0) != uint(v&1) {
		ry.Sub(secpP, ry)
	}

	rInv := new(big.Int).ModInverse(r, secpN)
	if rInv == nil {
		return "", errors.New("non-invertible r")
	}
	e := new(big.Int).SetBytes(eip191PersonalHash(message))
	e.Mod(e, secpN)

	// Q = r^{-1} * (s*R - e*G) = u1*G + u2*R
	negE := new(big.Int).Sub(secpN, e)
	negE.Mod(negE, secpN)
	u1 := new(big.Int).Mul(negE, rInv)
	u1.Mod(u1, secpN)
	u2 := new(big.Int).Mul(s, rInv)
	u2.Mod(u2, secpN)

	p1 := secpScalarMult(secpPoint{x: secpGx, y: secpGy}, u1)
	p2 := secpScalarMult(secpPoint{x: rx, y: ry}, u2)
	q := secpAdd(p1, p2)
	if q.x == nil || !secpIsOnCurve(q.x, q.y) {
		return "", errors.New("failed to recover valid public key")
	}

	pubUncompressed := make([]byte, 64)
	qxBytes := q.x.Bytes()
	qyBytes := q.y.Bytes()
	copy(pubUncompressed[32-len(qxBytes):32], qxBytes)
	copy(pubUncompressed[64-len(qyBytes):64], qyBytes)

	addrBytes := keccak256(pubUncompressed)[12:]
	return "0x" + hex.EncodeToString(addrBytes), nil
}

// ── Pure-Go Base58 & Solana Ed25519 SIWS Verifier ───────────────────

const b58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

func decodeBase58(input string) ([]byte, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return nil, errors.New("empty base58 string")
	}
	zeros := 0
	for zeros < len(input) && input[zeros] == '1' {
		zeros++
	}
	num := big.NewInt(0)
	radix := big.NewInt(58)
	for i := 0; i < len(input); i++ {
		idx := strings.IndexByte(b58Alphabet, input[i])
		if idx < 0 {
			return nil, fmt.Errorf("invalid base58 character %q", input[i])
		}
		num.Mul(num, radix)
		num.Add(num, big.NewInt(int64(idx)))
	}
	raw := num.Bytes()
	out := make([]byte, zeros+len(raw))
	copy(out[zeros:], raw)
	return out, nil
}

func encodeBase58(input []byte) string {
	if len(input) == 0 {
		return ""
	}
	zeros := 0
	for zeros < len(input) && input[zeros] == 0 {
		zeros++
	}
	num := new(big.Int).SetBytes(input)
	radix := big.NewInt(58)
	rem := new(big.Int)
	var chars []byte
	for num.Sign() > 0 {
		num.DivMod(num, radix, rem)
		chars = append(chars, b58Alphabet[rem.Int64()])
	}
	for i := 0; i < zeros; i++ {
		chars = append(chars, '1')
	}
	for i, j := 0, len(chars)-1; i < j; i, j = i+1, j-1 {
		chars[i], chars[j] = chars[j], chars[i]
	}
	return string(chars)
}

func decodeFlexibleSignature64(sigStr string) ([]byte, error) {
	s := strings.TrimSpace(sigStr)
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		if b, err := hex.DecodeString(s[2:]); err == nil && len(b) == 64 {
			return b, nil
		}
	}
	if len(s) == 128 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == 64 {
			return b, nil
		}
	}
	if b, err := decodeBase58(s); err == nil && len(b) == 64 {
		return b, nil
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil && len(b) == 64 {
		return b, nil
	}
	if b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "=")); err == nil && len(b) == 64 {
		return b, nil
	}
	return nil, errors.New("invalid 64-byte Solana Ed25519 signature")
}

func verifySolanaSignMessage(addressB58 string, message []byte, signature string) error {
	pubBytes, err := decodeBase58(addressB58)
	if err != nil || len(pubBytes) != ed25519.PublicKeySize {
		return errors.New("invalid 32-byte Solana public key")
	}
	sigBytes, err := decodeFlexibleSignature64(signature)
	if err != nil {
		return err
	}
	if !ed25519.Verify(ed25519.PublicKey(pubBytes), message, sigBytes) {
		return errors.New("solana ed25519 signature verification failed")
	}
	return nil
}

// ── SIWE / SIWS Message Builder & HTTP Handlers ─────────────────────

func buildSIWEMessage(chainType, domain, displayAddr, statement, uri string, chainID int, nonce string, issuedAt, expiresAt time.Time) string {
	netLabel := "Ethereum"
	if chainType == "solana" {
		netLabel = "Solana"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s wants you to sign in with your %s account:\n", domain, netLabel)
	fmt.Fprintf(&b, "%s\n\n", displayAddr)
	if statement != "" {
		fmt.Fprintf(&b, "%s\n\n", statement)
	}
	fmt.Fprintf(&b, "URI: %s\n", uri)
	b.WriteString("Version: 1\n")
	if chainType == "evm" {
		if chainID <= 0 {
			chainID = 1
		}
		fmt.Fprintf(&b, "Chain ID: %d\n", chainID)
	}
	fmt.Fprintf(&b, "Nonce: %s\n", nonce)
	fmt.Fprintf(&b, "Issued At: %s\n", issuedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "Expiration Time: %s", expiresAt.UTC().Format(time.RFC3339))
	return b.String()
}

func randomAlphaNumNonce(n int) string {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	raw := make([]byte, n)
	_, _ = rand.Read(raw)
	out := make([]byte, n)
	for i, b := range raw {
		out[i] = chars[int(b)%len(chars)]
	}
	return string(out)
}

func shortenWallet(addr string) string {
	if len(addr) <= 12 {
		return addr
	}
	return addr[:6] + "..." + addr[len(addr)-4:]
}

func mountWeb3Routes(r *gin.Engine, db *gorm.DB) {
	// 1. 生成 EIP-4361 SIWE / Solana SIWS 防重放挑战消息
	r.POST("/api/oauth/web3/challenge", func(c *gin.Context) {
		var in struct {
			ChainType   string `json:"chainType"`   // "evm" (default) | "solana"
			Address     string `json:"address"`     // 0x... or Solana Base58
			ChainID     int    `json:"chainId"`     // EVM chainId (default 1)
			Statement   string `json:"statement"`   // optional human-readable prompt
			ClientID    string `json:"clientId"`    // optional external broker client_id
			RedirectURI string `json:"redirectUri"` // optional external broker redirect_uri
			ExtState    string `json:"state"`       // optional external broker state
			Delivery    string `json:"delivery"`    // optional payload | ticket
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(400, gin.H{"error": "invalid request json"})
			return
		}

		chainType := strings.ToLower(strings.TrimSpace(in.ChainType))
		if chainType == "" {
			if strings.HasPrefix(strings.TrimSpace(in.Address), "0x") || strings.HasPrefix(strings.TrimSpace(in.Address), "0X") {
				chainType = "evm"
			} else {
				chainType = "solana"
			}
		}

		var canonicalAddr, displayAddr string
		switch chainType {
		case "evm":
			cs, err := eip55Checksum(in.Address)
			if err != nil {
				c.JSON(400, gin.H{"error": "invalid EVM wallet address (expected 0x + 40 hex chars)"})
				return
			}
			displayAddr = cs
			canonicalAddr = strings.ToLower(cs)
		case "solana":
			pub, err := decodeBase58(in.Address)
			if err != nil || len(pub) != ed25519.PublicKeySize {
				c.JSON(400, gin.H{"error": "invalid Solana wallet address (expected 32-byte Base58 public key)"})
				return
			}
			displayAddr = strings.TrimSpace(in.Address)
			canonicalAddr = displayAddr
		default:
			c.JSON(400, gin.H{"error": "unsupported chainType (allowed: evm, solana)"})
			return
		}

		cid := strings.ToLower(strings.TrimSpace(in.ClientID))
		redir := strings.TrimSpace(in.RedirectURI)
		if cid != "" {
			var cl OAuthClientRow
			if err := db.Where("client_id = ? AND enabled = ?", cid, true).First(&cl).Error; err != nil {
				c.JSON(403, gin.H{"error": "unknown or disabled oauth client"})
				return
			}
			if !providerAllowedForClient("web3", cl.AllowedProviders) && !providerAllowedForClient(chainType, cl.AllowedProviders) {
				c.JSON(403, gin.H{"error": "wallet login is not enabled for this client"})
				return
			}
			if !matchRedirectAllowlist(redir, cl.AllowedRedirects) {
				c.JSON(403, gin.H{"error": "redirect_uri is not in client allowlist"})
				return
			}
		}

		baseURI := selfURL()
		domain := "localhost"
		if u, err := url.Parse(baseURI); err == nil && u.Host != "" {
			domain = u.Host
		}
		if cid != "" && redir != "" {
			if ru, err := url.Parse(redir); err == nil && ru.Host != "" {
				domain = ru.Host
				baseURI = ru.Scheme + "://" + ru.Host
			}
		}

		stmt := strings.TrimSpace(in.Statement)
		if stmt == "" {
			stmt = "Sign in securely to PlatFarm with your non-custodial wallet (no gas fee, private key never leaves your wallet)."
		}
		if strings.ContainsAny(stmt, "\r\n") {
			c.JSON(400, gin.H{"error": "statement must be a single line"})
			return
		}

		now := time.Now().UTC()
		exp := now.Add(web3ChallengeTTL)
		nonce := randomAlphaNumNonce(16)
		chainID := in.ChainID
		if chainID <= 0 {
			chainID = 1
		}
		msg := buildSIWEMessage(chainType, domain, displayAddr, stmt, baseURI, chainID, nonce, now, exp)

		st.putCodeTTL("w3n:"+nonce, map[string]any{
			"chainType":     chainType,
			"canonicalAddr": canonicalAddr,
			"displayAddr":   displayAddr,
			"chainId":       chainID,
			"domain":        domain,
			"message":       msg,
			"clientId":      cid,
			"redirectUri":   redir,
			"extState":      strings.TrimSpace(in.ExtState),
			"delivery":      strings.TrimSpace(in.Delivery),
			"expUnix":       exp.Unix(),
		}, web3ChallengeTTL)

		c.JSON(200, gin.H{
			"nonce":     nonce,
			"chainType": chainType,
			"address":   displayAddr,
			"message":   msg,
			"expiresAt": exp.Format(time.RFC3339),
		})
	})

	verifyWalletChallenge := func(c *gin.Context) (*ExternalProfile, map[string]any, bool) {
		var in struct {
			Nonce     string `json:"nonce"`
			Message   string `json:"message"`
			Signature string `json:"signature"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(400, gin.H{"error": "invalid request json"})
			return nil, nil, false
		}
		nonce := strings.TrimSpace(in.Nonce)
		if nonce == "" || strings.TrimSpace(in.Signature) == "" {
			c.JSON(400, gin.H{"error": "nonce and signature are required"})
			return nil, nil, false
		}
		stored := st.takeCode("w3n:" + nonce)
		if stored == nil {
			c.JSON(401, gin.H{"error": "invalid, expired, or already consumed wallet challenge nonce"})
			return nil, nil, false
		}
		expectedMsg, _ := stored["message"].(string)
		msgToVerify := in.Message
		if msgToVerify == "" {
			msgToVerify = expectedMsg
		}
		if msgToVerify != expectedMsg {
			c.JSON(401, gin.H{"error": "signed message does not match issued challenge"})
			return nil, nil, false
		}

		chainType, _ := stored["chainType"].(string)
		canonicalAddr, _ := stored["canonicalAddr"].(string)
		displayAddr, _ := stored["displayAddr"].(string)

		switch chainType {
		case "evm":
			recovered, err := recoverEVMPersonalSignAddress([]byte(msgToVerify), in.Signature)
			if err != nil {
				c.JSON(401, gin.H{"error": "EVM signature verification failed: " + err.Error()})
				return nil, nil, false
			}
			if subtle.ConstantTimeCompare([]byte(strings.ToLower(recovered)), []byte(strings.ToLower(canonicalAddr))) != 1 {
				c.JSON(401, gin.H{"error": "recovered EVM address does not match challenged wallet"})
				return nil, nil, false
			}
		case "solana":
			if err := verifySolanaSignMessage(canonicalAddr, []byte(msgToVerify), in.Signature); err != nil {
				c.JSON(401, gin.H{"error": err.Error()})
				return nil, nil, false
			}
		default:
			c.JSON(400, gin.H{"error": "invalid challenge chainType"})
			return nil, nil, false
		}

		chainID := 1
		if f, ok := stored["chainId"].(float64); ok && int(f) > 0 {
			chainID = int(f)
		}
		cleanID := strings.TrimPrefix(canonicalAddr, "0x")
		if len(cleanID) > 12 {
			cleanID = cleanID[:8] + cleanID[len(cleanID)-4:]
		}
		profile := &ExternalProfile{
			Provider:    chainType,
			Subject:     canonicalAddr,
			DisplayName: shortenWallet(displayAddr),
			Username:    chainType + "_" + cleanID,
			Extra: map[string]any{
				"chainType":     chainType,
				"chainId":       chainID,
				"walletAddress": displayAddr,
			},
		}
		return profile, stored, true
	}

	// 2. 钱包签名验签登录（自动兼容：默认系统内签发 JWT + 第三方 DApp 白名单加密重定向跳板）
	r.POST("/api/oauth/web3/verify", func(c *gin.Context) {
		profile, stored, ok := verifyWalletChallenge(c)
		if !ok {
			return
		}
		cid, _ := stored["clientId"].(string)
		redir, _ := stored["redirectUri"].(string)
		extState, _ := stored["extState"].(string)
		reqDelivery, _ := stored["delivery"].(string)

		// 分支 A：第三方外部 DApp 白名单加密重定向跳板
		if cid != "" {
			var cl OAuthClientRow
			if err := db.Where("client_id = ? AND enabled = ?", cid, true).First(&cl).Error; err != nil {
				c.JSON(403, gin.H{"error": "oauth client disabled"})
				return
			}
			if !matchRedirectAllowlist(redir, cl.AllowedRedirects) {
				c.JSON(403, gin.H{"error": "redirect_uri no longer allowed"})
				return
			}
			signingSecret, derr := decryptSecret(db, cl.SigningSecretEnc)
			if derr != nil || signingSecret == "" {
				c.JSON(500, gin.H{"error": "client signing secret unavailable"})
				return
			}
			exchangeCode := ""
			if cl.IssuePlatformUser {
				tokens, exErr := exchangeExternal(profile)
				if exErr != nil {
					c.JSON(500, gin.H{"error": exErr.Error()})
					return
				}
				exchangeCode = newState()
				st.putCode(exchangeCode, tokens)
			}
			now := time.Now().Unix()
			assertion := ExternalAssertion{
				ClientID:     cl.ClientID,
				Provider:     profile.Provider,
				Subject:      profile.Subject,
				DisplayName:  profile.DisplayName,
				Username:     profile.Username,
				Extra:        profile.Extra,
				State:        extState,
				ExchangeCode: exchangeCode,
				IssuedAt:     now,
				ExpiresAt:    now + 300,
			}
			delivery := firstNonEmpty(reqDelivery, cl.DeliveryMode, "payload")
			var redirectURL string
			var berr error
			if delivery == "ticket" {
				ticket := newState()
				st.putCode("ext:"+ticket, map[string]any{
					"clientId":     assertion.ClientID,
					"provider":     assertion.Provider,
					"subject":      assertion.Subject,
					"displayName":  assertion.DisplayName,
					"username":     assertion.Username,
					"extra":        assertion.Extra,
					"state":        assertion.State,
					"exchangeCode": assertion.ExchangeCode,
					"iat":          assertion.IssuedAt,
					"exp":          assertion.ExpiresAt,
				})
				redirectURL, berr = buildSignedTicketRedirectURL(redir, cl.ClientID, signingSecret, ticket, extState)
			} else {
				redirectURL, berr = buildSignedPayloadRedirectURL(redir, cl, signingSecret, assertion)
			}
			if berr != nil {
				c.JSON(500, gin.H{"error": berr.Error()})
				return
			}
			c.JSON(200, gin.H{
				"mode":        "external_redirect",
				"provider":    profile.Provider,
				"address":     profile.Extra["walletAddress"],
				"redirectUrl": redirectURL,
			})
			return
		}

		// 分支 B：默认系统内钱包免密登录（签发同源 pf_access Cookie + JWT 对 + 一次性 exchangeCode）
		tokens, err := exchangeExternal(profile)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		once := newState()
		st.putCode(once, tokens)
		if accessTok, ok := tokens["accessToken"].(string); ok && accessTok != "" {
			secureCookie := strings.EqualFold(strings.TrimSpace(c.GetHeader("X-Forwarded-Proto")), "https") || c.Request.TLS != nil
			c.SetCookie("pf_access", accessTok, 7200, "/", "", secureCookie, true)
		}
		c.JSON(200, gin.H{
			"mode":         "platform",
			"provider":     profile.Provider,
			"address":      profile.Extra["walletAddress"],
			"exchangeCode": once,
			"tokens":       tokens,
		})
	})

	// 3. 已登录账号绑定 Web3 钱包（支持一人同时绑定多条 EVM / Solana 地址）
	r.POST("/api/oauth/web3/bind", func(c *gin.Context) {
		rawTok := extractBearerOrCookie(c)
		claims, err := identity(c)
		if err != nil || claims == nil || rawTok == "" {
			c.JSON(401, gin.H{"error": "authentication required to bind wallet"})
			return
		}
		profile, _, ok := verifyWalletChallenge(c)
		if !ok {
			return
		}
		if err := bindExternal(rawTok, profile); err != nil {
			status := http.StatusBadGateway
			if bytes.Contains([]byte(err.Error()), []byte("already bound")) {
				status = http.StatusConflict
			}
			c.JSON(status, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{
			"ok":       true,
			"userId":   claims.UserId,
			"provider": profile.Provider,
			"address":  profile.Extra["walletAddress"],
		})
	})
}

func extractBearerOrCookie(c *gin.Context) string {
	h := strings.TrimSpace(c.GetHeader("Authorization"))
	if strings.HasPrefix(h, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	}
	if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
		return strings.TrimSpace(ck)
	}
	return ""
}
