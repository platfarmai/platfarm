package pfnet

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type staticResolver struct {
	addrs map[string][]netip.Addr
}

func (r *staticResolver) LookupNetIP(_ context.Context, _ string, host string) ([]netip.Addr, error) {
	return r.addrs[strings.ToLower(host)], nil
}

func TestIsBlockedIP(t *testing.T) {
	blocked := []string{
		"0.0.0.0",
		"0.1.2.3",
		"127.0.0.1",
		"127.255.255.254",
		"::1",
		"::",
		"::ffff:127.0.0.1",
		"::ffff:10.0.0.8",
		"::ffff:169.254.169.254",
		"10.0.0.1",
		"172.16.0.1",
		"172.31.255.254",
		"192.168.1.1",
		"169.254.169.254",
		"fe80::1",
		"fc00::1",
		"fd12:3456:789a::1",
		"100.64.0.1",
		"100.127.255.254",
		"198.18.0.1",
		"198.19.255.254",
		"192.0.2.10",
		"198.51.100.10",
		"203.0.113.10",
		"2001:db8::1",
		"224.0.0.1",
		"ff02::1",
		"255.255.255.255",
	}
	for _, raw := range blocked {
		addr := netip.MustParseAddr(raw)
		if !IsBlockedIP(addr) {
			t.Errorf("expected IsBlockedIP(%s) = true, got false", raw)
		}
	}
	if !IsBlockedIP(netip.Addr{}) {
		t.Errorf("expected zero invalid netip.Addr to be blocked")
	}

	public := []string{
		"1.1.1.1",
		"8.8.8.8",
		"93.184.216.34",
		"172.15.255.254",
		"172.32.0.1",
		"100.63.255.254",
		"100.128.0.1",
		"2606:4700:4700::1111",
	}
	for _, raw := range public {
		addr := netip.MustParseAddr(raw)
		if IsBlockedIP(addr) {
			t.Errorf("expected IsBlockedIP(%s) = false, got true", raw)
		}
	}
}

func TestValidateExternalURL(t *testing.T) {
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "")
	t.Setenv("PF_ALLOW_LOCAL_WEBHOOKS", "")
	t.Setenv("CHAIN_ALLOW_LOCAL_RPC", "")

	bad := []string{
		"",
		"ftp://example.com/file",
		"file:///etc/passwd",
		"gopher://127.0.0.1:6379/_INFO",
		"http://",
		"https://alice:secret@example.com/hook",
		"http://localhost:8080/api",
		"http://localhost.:8080/api",
		"http://sub.localhost/api",
		"http://host.docker.internal:8080",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://printer.local/admin",
		"http://auth:8080/internal/auth/users",
		"http://auth.:8080/internal/auth/users",
		"http://svc-audit.:8080/internal/audit/events",
		"http://svc-billing:8080/api/billing/topup",
		"http://gateway:8000/api/config/items",
		"http://redis:6379",
		"http://postgres:5432",
		"http://minio:9000",
		"http://loki:3100",
		"http://ai-cli-worker:8090",
		"http://127.0.0.1:8080",
		"http://[::1]:8080",
		"http://[::ffff:127.0.0.1]:8080",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.5/secret",
		"http://172.18.0.4:8080",
		"http://192.168.1.10/admin",
		"http://100.64.1.2/cgnat",
		"http://0177.0.0.1/octal",
		"http://2130706433/decimal",
	}
	for _, u := range bad {
		if err := ValidateExternalURL(u); err == nil {
			t.Errorf("expected ValidateExternalURL(%q) to fail, got nil", u)
		}
	}

	good := []string{
		"https://api.stripe.com/v1/charges",
		"https://hooks.slack.com./services/T00/B00/XX",
		"http://93.184.216.34:8080/webhook",
		"https://[2606:4700:4700::1111]/dns-query",
	}
	for _, u := range good {
		if err := ValidateExternalURL(u); err != nil {
			t.Errorf("expected ValidateExternalURL(%q) to pass, got %v", u, err)
		}
	}

	// Local test override permits loopback/local servers in unit tests, while still blocking userinfo & bad schemes.
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "1")
	if err := ValidateExternalURL("http://127.0.0.1:18080/hook"); err != nil {
		t.Fatalf("expected 127.0.0.1 allowed when PFNET_ALLOW_LOCAL_TEST=1, got %v", err)
	}
	if err := ValidateExternalURL("https://user:pass@127.0.0.1:18080/hook"); err == nil {
		t.Fatalf("expected userinfo still rejected even when PFNET_ALLOW_LOCAL_TEST=1")
	}
}

func TestIsInternalServiceURL(t *testing.T) {
	valid := map[string]string{
		"http://auth:8080/internal/auth/users":     "auth",
		"http://gateway:8000/api/users/me":         "gateway",
		"http://svc-billing:8080/api/billing/hold": "svc-billing",
		"https://SVC-PAY:8443/api/pay/v1/orders":   "svc-pay",
	}
	for u, want := range valid {
		got, ok := IsInternalServiceURL(u)
		if !ok || got != want {
			t.Errorf("IsInternalServiceURL(%q) = (%q, %v), want (%q, true)", u, got, ok, want)
		}
	}

	invalid := []string{
		"https://svc-evil.com/steal",
		"http://svc-pay.attacker.org",
		"http://auth.:8080/internal",
		"http://svc-pay.:8080",
		"http://svc-:8080",
		"http://postgres:5432",
		"http://redis:6379",
		"http://127.0.0.1:8080",
		"ftp://svc-pay:8080",
		"http://user:pass@svc-pay:8080",
	}
	for _, u := range invalid {
		if got, ok := IsInternalServiceURL(u); ok {
			t.Errorf("expected IsInternalServiceURL(%q) = false, got (%q, true)", u, got)
		}
	}
}

func TestNewSafeExternalClient_DNSRebindingAndRedirects(t *testing.T) {
	// 1. DNS Rebinding protection: domain resolves to [publicIP, 127.0.0.1] -> MUST abort before dialing!
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "")
	t.Setenv("PF_ALLOW_LOCAL_WEBHOOKS", "")
	t.Setenv("CHAIN_ALLOW_LOCAL_RPC", "")
	t.Setenv("PF_OUTBOUND_PROXY", "")
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("https_proxy", "")

	var hitLocal atomic.Int32
	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitLocal.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer localSrv.Close()

	port := strings.Split(localSrv.Listener.Addr().String(), ":")[1]
	rebindClient := newSafeExternalClientWithResolver(3*time.Second, &staticResolver{
		addrs: map[string][]netip.Addr{
			"rebind.evil.example": {
				netip.MustParseAddr("93.184.216.34"),
				netip.MustParseAddr("127.0.0.1"),
			},
		},
	})
	if _, err := rebindClient.Get("http://rebind.evil.example:" + port + "/steal"); err == nil {
		t.Fatalf("expected DNS rebinding target to be blocked")
	}
	if hitLocal.Load() != 0 {
		t.Fatalf("local server was dialed despite DNS rebinding guard!")
	}

	// 2. Redirect to internal metadata IP or core-net container is blocked even if first hop was allowed.
	redirectToInternal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://svc-config:8080/api/config/items", http.StatusTemporaryRedirect)
	}))
	defer redirectToInternal.Close()

	// Enable local test only to reach first hop? No: test SSRF redirect without local test by checking CheckRedirect directly,
	// and also test cross-origin header stripping + 5-redirect cap across two local test servers.
	safeCli := NewSafeExternalClient(3 * time.Second)
	reqInternalRedirect, _ := http.NewRequest(http.MethodGet, "http://svc-config:8080/api/config/items", nil)
	origReq, _ := http.NewRequest(http.MethodGet, "https://example.com/start", nil)
	if err := safeCli.CheckRedirect(reqInternalRedirect, []*http.Request{origReq}); err == nil {
		t.Fatalf("expected CheckRedirect to block redirect to internal service")
	}

	// 3. Cross-origin redirect strips Authorization, Cookie, and X-PF-* headers, and caps at 5 redirects.
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "1")
	var gotAuth, gotCookie, gotXPF string
	dstSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCookie = r.Header.Get("Cookie")
		gotXPF = r.Header.Get("X-PF-User-Token")
		w.WriteHeader(http.StatusOK)
	}))
	defer dstSrv.Close()

	srcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dstSrv.URL+"/landed", http.StatusTemporaryRedirect)
	}))
	defer srcSrv.Close()

	reqCross, _ := http.NewRequest(http.MethodGet, srcSrv.URL+"/go", nil)
	reqCross.Header.Set("Authorization", "Bearer secret-jwt")
	reqCross.Header.Set("Cookie", "pf_access=secret-cookie")
	reqCross.Header.Set("X-PF-User-Token", "user-jwt")
	resp, err := safeCli.Do(reqCross)
	if err != nil {
		t.Fatalf("cross-origin redirect failed: %v", err)
	}
	resp.Body.Close()
	if gotAuth != "" || gotCookie != "" || gotXPF != "" {
		t.Fatalf("sensitive headers leaked across cross-origin redirect: auth=%q cookie=%q xpf=%q", gotAuth, gotCookie, gotXPF)
	}

	loopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/loop", http.StatusFound)
	}))
	defer loopSrv.Close()

	if _, err := safeCli.Get(loopSrv.URL + "/loop"); err == nil || !strings.Contains(err.Error(), "stopped after 5 redirects") {
		t.Fatalf("expected 5-redirect cap error, got %v", err)
	}
}

func TestSafeClientWithConfiguredOutboundProxyAndHelpers(t *testing.T) {
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "")
	t.Setenv("PF_ALLOW_LOCAL_WEBHOOKS", "")
	t.Setenv("CHAIN_ALLOW_LOCAL_RPC", "")

	// Local loopback proxy simulates PF_OUTBOUND_PROXY=http://mihomo:7890 (private/loopback proxy).
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("proxied-ok"))
	}))
	defer proxySrv.Close()

	t.Setenv("PF_OUTBOUND_PROXY", proxySrv.URL)
	cli := NewSafeExternalClient(3 * time.Second)

	// 1. Valid external destination MUST succeed through the local/private PF_OUTBOUND_PROXY!
	resp, err := cli.Get("http://example.com/ok")
	if err != nil {
		t.Fatalf("expected valid external URL to succeed via PF_OUTBOUND_PROXY, got %v", err)
	}
	resp.Body.Close()
	if proxyHits.Load() != 1 {
		t.Fatalf("expected proxyHits=1, got %d", proxyHits.Load())
	}

	// 2. Internal core-net / loopback destination MUST STILL be blocked before reaching the proxy!
	if _, err := cli.Get("http://svc-config:8080/api/config/items"); err == nil {
		t.Fatalf("expected internal core-net URL blocked even with PF_OUTBOUND_PROXY set")
	}
	if _, err := cli.Get("http://127.0.0.1:8080/admin"); err == nil {
		t.Fatalf("expected loopback URL blocked even with PF_OUTBOUND_PROXY set")
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("blocked internal URLs must never reach proxy, got hits=%d", proxyHits.Load())
	}

	// 3. IsTrustedIngressPeer checks local/private TCP peer only.
	if !IsTrustedIngressPeer("127.0.0.1:44321") || !IsTrustedIngressPeer("172.18.0.2:8080") || !IsTrustedIngressPeer("10.0.0.5:9000") {
		t.Fatalf("expected loopback/private peers trusted")
	}
	if IsTrustedIngressPeer("203.0.113.5:44321") || IsTrustedIngressPeer("8.8.8.8:443") || IsTrustedIngressPeer("") {
		t.Fatalf("expected public/empty peers rejected")
	}

	// 4. ClipUTF8 truncates cleanly on multi-byte rune boundaries without corrupting UTF-8.
	if got := ClipUTF8("你好世界ABC", 7); got != "你好" {
		t.Fatalf("ClipUTF8('你好世界ABC', 7) = %q, want '你好'", got)
	}
	if got := ClipUTF8("abc\xffdef", 10); got != "abcdef" {
		t.Fatalf("ClipUTF8 invalid bytes = %q, want 'abcdef'", got)
	}
}
