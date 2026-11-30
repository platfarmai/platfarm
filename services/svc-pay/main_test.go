package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"platfarm/svc-pay/channel"
)

// TestMain：设置了 PAY_TEST_DATABASE_URL 时连库、重建 schema、跑迁移，否则 DB 用例自行 Skip。
// 密钥随机生成（密封/解封只需进程内一致）。
func TestMain(m *testing.M) {
	secretKey = make([]byte, 32)
	_, _ = rand.Read(secretKey)
	gin.SetMode(gin.TestMode)
	log.SetOutput(os.Stderr)

	if url := os.Getenv("PAY_TEST_DATABASE_URL"); url != "" {
		ctx := context.Background()
		pool, err := pgxpool.New(ctx, url)
		if err != nil {
			fmt.Println("test db:", err)
			os.Exit(1)
		}
		if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
			fmt.Println("reset schema:", err)
			os.Exit(1)
		}
		if err := runMigrations(ctx, pool); err != nil {
			fmt.Println("migrate:", err)
			os.Exit(1)
		}
		db = pool
	}
	registerStubChannel()
	registerControlledStub()
	os.Exit(m.Run())
}

func requireDB(t *testing.T) {
	t.Helper()
	if db == nil {
		t.Skip("PAY_TEST_DATABASE_URL 未设置，跳过数据库用例")
	}
}

// ── 测试路由：用 X-Test-User 头伪造身份 ────────────────────────

// testUsers id → claims；角色由 roleChecker 桩决定。
var testUsers = map[string]*Claims{
	"admin":    {TokenType: "access", UserId: 1, Username: "admin", Role: "admin"},
	"op":       {TokenType: "access", UserId: 7, Username: "op", Role: "user"},
	"reviewer": {TokenType: "access", UserId: 8, Username: "reviewer", Role: "user"},
	"nobody":   {TokenType: "access", UserId: 9, Username: "nobody", Role: "user"},
}

var testGrants = map[int]map[string]bool{
	7: {roleOperator: true},
	8: {roleOperator: true, roleReviewer: true},
}

func stubRoleChecker(_ context.Context, _ string, userID int, role string) (bool, error) {
	return testGrants[userID][role], nil
}

func testRouter() *gin.Engine {
	roleChecker = stubRoleChecker
	r := gin.New()
	withClaims := func(c *gin.Context) {
		u, ok := testUsers[c.GetHeader("X-Test-User")]
		if !ok {
			c.AbortWithStatusJSON(401, gin.H{"error": "no test user"})
			return
		}
		c.Set("claims", u)
	}
	registerAdminRoutes(r.Group(mount+"/admin", withClaims))
	registerPortalRoutes(r.Group(mount+"/portal", withClaims))
	return r
}

type resp struct {
	Code int
	Body map[string]any
}

func call(t *testing.T, r *gin.Engine, user, method, path string, body any) resp {
	t.Helper()
	var rdr *strings.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rdr = strings.NewReader(string(raw))
	} else {
		rdr = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-User", user)
	req.Header.Set("Authorization", "Bearer test-"+user)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	out := resp{Code: w.Code, Body: map[string]any{}}
	_ = json.Unmarshal(w.Body.Bytes(), &out.Body)
	return out
}

func callRaw(t *testing.T, r *gin.Engine, user, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("X-Test-User", user)
	req.Header.Set("Authorization", "Bearer test-"+user)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func mustCode(t *testing.T, r resp, want int) {
	t.Helper()
	if r.Code != want {
		t.Fatalf("status %d, want %d: %v", r.Code, want, r.Body)
	}
}

// ── 桩渠道：同时实现 PayChannel + OnboardingChannel，行为可按用例调整 ─────

type stubChannel struct {
	mu          sync.Mutex
	uploads     []string
	submitErr   error
	view        channel.ApplymentView
	queryErr    error // QueryApplyment 返回的错误：模拟轮询渠道失败
	payResult   channel.Result
	queryResult channel.Result
	// M3
	receivers   []channel.ReceiverIn
	shareResult channel.DivisionResult
	queryShare  channel.DivisionResult
	shareCalls  int
	billRows    []channel.BillRow
	billErr     error
	// 订单生命周期
	closeErr     error
	closeCalls   int
	notify       *channel.Notify // ParseNotify 的返回；nil 表示验签失败
	lastProvider map[string]string
	refundRes    *channel.Result // Refund 的返回；nil 表示成功
	refundErr    error           // Refund 返回错误：适配器在发出请求前就拒绝了
	refundCalls  []string
	// 恢复
	shareNos      []string
	queryRefund   channel.Result
	refundQueries []string
	uploadData    map[string]string // 文件名 → 渠道收到的字节
}

func (s *stubChannel) AddReceiver(_ context.Context, in channel.ReceiverIn) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.Account == "BAD" {
		return fmt.Errorf("add receiver: PARAM_ERROR 账户不存在")
	}
	s.receivers = append(s.receivers, in)
	return nil
}
func (s *stubChannel) Share(_ context.Context, in channel.DivisionIn) (channel.DivisionResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shareCalls++
	s.shareNos = append(s.shareNos, in.DivisionNo)
	return s.shareResult, nil
}
func (s *stubChannel) QueryRefund(_ context.Context, ref channel.RefundRef) (channel.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refundQueries = append(s.refundQueries, ref.RefundOrderID)
	return s.queryRefund, nil
}
func (s *stubChannel) QueryShare(_ context.Context, _ channel.DivisionRef) (channel.DivisionResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.queryShare, nil
}
func (s *stubChannel) FinishShare(_ context.Context, _ channel.DivisionRef) (channel.DivisionResult, error) {
	return channel.DivisionResult{State: channel.StateSuccess}, nil
}
func (s *stubChannel) TradeBill(_ context.Context, _, _ string, _, _ map[string]string) ([]channel.BillRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.billRows, s.billErr
}

var (
	_ channel.SharingChannel = (*stubChannel)(nil)
	_ channel.BillChannel    = (*stubChannel)(nil)
	_ channel.RefundQuerier  = (*stubChannel)(nil)
)

var stub = &stubChannel{}

var registerStubOnce sync.Once

func registerStubChannel() {
	registerStubOnce.Do(func() { channel.Register(stub) })
}

// controlledStub 归集模式桩。余额由用例设定；提现/结算确认的结果可按用例切换。
type controlledStub struct {
	stubChannel
	mu            sync.Mutex
	available     int64
	pending       int64
	balanceErr    error
	settleRes     channel.Result
	withdrawRes   channel.Result
	queryRes      channel.Result
	settleCalls   int
	withdrawCalls int
	settleNos     []string
	withdrawNos   []string
}

func (c *controlledStub) IfCode() string   { return "stub_controlled" }
func (c *controlledStub) FundMode() string { return channel.FundControlled }
func (c *controlledStub) Ways() []string   { return []string{"STUB_PAY"} }

func (c *controlledStub) SettleConfirm(_ context.Context, in channel.SettleIn) (channel.Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.settleCalls++
	c.settleNos = append(c.settleNos, in.SettleNo)
	return c.settleRes, nil
}
func (c *controlledStub) Withdraw(_ context.Context, in channel.WithdrawIn) (channel.Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.withdrawCalls++
	c.withdrawNos = append(c.withdrawNos, in.WithdrawNo)
	return c.withdrawRes, nil
}
func (c *controlledStub) QueryWithdraw(_ context.Context, _ channel.WithdrawRef) (channel.Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.queryRes, nil
}
func (c *controlledStub) Balance(context.Context, map[string]string, map[string]string) (channel.Balance, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return channel.Balance{Available: c.available, Pending: c.pending}, c.balanceErr
}

var ctrlStub = &controlledStub{}

// settleOnlyStub 直付通形态的归集桩：能确认结算、能分账，没有提现（资金直接到二级商户结算账户）。
type settleOnlyStub struct {
	stubChannel
	mu        sync.Mutex
	settleRes channel.Result
	holds     []bool
	amounts   []int64
}

func (z *settleOnlyStub) IfCode() string   { return "stub_zft" }
func (z *settleOnlyStub) FundMode() string { return channel.FundControlled }
func (z *settleOnlyStub) Ways() []string   { return []string{"STUB_PAY"} }
func (z *settleOnlyStub) SettleConfirm(_ context.Context, in channel.SettleIn) (channel.Result, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.holds = append(z.holds, in.HoldForDivision)
	z.amounts = append(z.amounts, in.Amount)
	return z.settleRes, nil
}

var zftStub = &settleOnlyStub{}

var registerCtrlOnce sync.Once

func registerControlledStub() {
	registerCtrlOnce.Do(func() {
		channel.Register(ctrlStub)
		channel.Register(zftStub)
	})
}

var (
	_ channel.SettleChannel   = (*controlledStub)(nil)
	_ channel.WithdrawChannel = (*controlledStub)(nil)
)

func (s *stubChannel) IfCode() string   { return "stub_channel" }
func (s *stubChannel) FundMode() string { return channel.FundDirect }
func (s *stubChannel) Ways() []string   { return []string{"STUB_PAY"} }
func (s *stubChannel) Pay(_ context.Context, _ channel.PayIn) (channel.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.payResult, nil
}
func (s *stubChannel) Query(_ context.Context, _ channel.OrderRef) (channel.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.queryResult, nil
}
func (s *stubChannel) Close(context.Context, channel.OrderRef) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeCalls++
	return s.closeErr
}
func (s *stubChannel) Refund(_ context.Context, in channel.RefundIn) (channel.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refundCalls = append(s.refundCalls, in.RefundOrderID)
	if s.refundErr != nil {
		return channel.Result{}, s.refundErr
	}
	if s.refundRes != nil {
		return *s.refundRes, nil
	}
	return channel.Result{State: channel.StateSuccess, ChannelOrderNo: "RF1"}, nil
}
func (s *stubChannel) ParseNotify(_ *http.Request, provider map[string]string) (channel.Notify, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastProvider = provider
	if s.notify == nil {
		return channel.Notify{}, fmt.Errorf("stub has no notify")
	}
	return *s.notify, nil
}

// reset 清掉生命周期相关的桩状态，用例之间互不影响。
func (s *stubChannel) resetLifecycle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queryResult, s.payResult = channel.Result{}, channel.Result{}
	s.closeErr, s.closeCalls, s.notify, s.lastProvider, s.refundRes, s.refundCalls = nil, 0, nil, nil, nil, nil
	s.refundErr = nil
	s.shareNos, s.queryRefund, s.refundQueries = nil, channel.Result{}, nil
}
func (s *stubChannel) UploadMedia(_ context.Context, filename string, data []byte, _ map[string]string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uploads = append(s.uploads, filename)
	if s.uploadData == nil {
		s.uploadData = map[string]string{}
	}
	s.uploadData[filename] = string(data)
	return "MEDIA-" + filename, nil
}
func (s *stubChannel) SubmitApplyment(_ context.Context, in channel.ApplymentIn) (channel.ApplymentResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.submitErr != nil {
		return channel.ApplymentResult{}, s.submitErr
	}
	if in.Payload.LegalPerson.IDNo == "" || strings.HasPrefix(in.Payload.LegalPerson.IDNo, "sealed") {
		return channel.ApplymentResult{}, fmt.Errorf("payload not opened")
	}
	for kind := range in.Payload.Images {
		if in.Media[kind] == "" {
			return channel.ApplymentResult{}, fmt.Errorf("media %s not uploaded", kind)
		}
	}
	return channel.ApplymentResult{ChannelApplymentID: "CH-" + in.BusinessCode, Unexpressed: []string{"rates"}}, nil
}
func (s *stubChannel) QueryApplyment(_ context.Context, _ string, _ map[string]string) (channel.ApplymentView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.queryErr != nil {
		return channel.ApplymentView{}, s.queryErr
	}
	return s.view, nil
}

func (s *stubChannel) setView(v channel.ApplymentView) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.view = v
}

// ── 种子数据 ────────────────────────────────────────────────

// seedSuccessOrder 直接落一笔已成功的支付单（绕过渠道），返回订单。
func seedSuccessOrder(t *testing.T, mchNo, isvNo, appID, payOrderID string, amount int64, feeBps, rebateBps int) Order {
	t.Helper()
	ctx := context.Background()
	o := Order{
		PayOrderID: payOrderID, MchNo: mchNo, IsvNo: isvNo, AppID: appID, MchType: 2, MchOrderNo: "M-" + payOrderID,
		IfCode: "stub_channel", WayCode: "STUB_PAY", Amount: amount, Currency: "CNY", FeeRateBps: feeBps,
		FeeAmount: feeAmount(amount, feeBps), Subject: "t", RebateRateBps: rebateBps, RebateAmount: feeAmount(amount, rebateBps),
	}
	saved, dup, err := insertOrder(ctx, o)
	if err != nil || dup {
		t.Fatalf("seed order: %v dup=%v", err, dup)
	}
	if ok, err := casOrder(ctx, saved.PayOrderID, orderCreated, orderSuccess, "T-"+payOrderID, "openid", "", ""); err != nil || !ok {
		t.Fatalf("seed success: %v", err)
	}
	saved, _ = findOrder(ctx, payOrderID)
	return saved
}

// seedApp 建应用（商户须已存在），返回 App 与明文密钥。
func seedApp(t *testing.T, mchNo, appID string) (App, string) {
	t.Helper()
	secret := "s3cret-" + appID
	sealed, err := seal(secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(context.Background(), `INSERT INTO pay_app (app_id, app_name, mch_no, app_secret)
		VALUES ($1,$1,$2,$3) ON CONFLICT (app_id) DO NOTHING`, appID, mchNo, sealed); err != nil {
		t.Fatal(err)
	}
	app, err := loadApp(context.Background(), appID)
	if err != nil {
		t.Fatal(err)
	}
	return app, secret
}

// seedMerchantParams 商户侧渠道参数（sub_mchid 等）。
func seedMerchantParams(t *testing.T, mchNo, ifCode string, params map[string]string) {
	t.Helper()
	sealed, err := mustSealParams(params)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(context.Background(), `INSERT INTO pay_channel_config (owner_type, owner_id, if_code, if_params)
		VALUES ('merchant',$1,$2,$3) ON CONFLICT (owner_type, owner_id, if_code) DO UPDATE SET if_params=$3`, mchNo, ifCode, sealed); err != nil {
		t.Fatal(err)
	}
}

// seedISVAndMerchant 建服务商 + 挂在其下的特约商户 + 服务商渠道参数，返回 mchNo。
func seedISVAndMerchant(t *testing.T, isvNo, mchNo, ifCode string) {
	t.Helper()
	ctx := context.Background()
	if _, err := db.Exec(ctx, `INSERT INTO pay_isv (isv_no, isv_name) VALUES ($1,$1) ON CONFLICT DO NOTHING`, isvNo); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO pay_merchant (mch_no, mch_name, mch_type, isv_no) VALUES ($1,$1,2,$2)
		ON CONFLICT (mch_no) DO UPDATE SET isv_no=$2`, mchNo, isvNo); err != nil {
		t.Fatal(err)
	}
	sealed, err := mustSealParams(map[string]string{"sp_mchid": "1900000109"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO pay_channel_config (owner_type, owner_id, if_code, if_params)
		VALUES ('isv',$1,$2,$3) ON CONFLICT (owner_type, owner_id, if_code) DO UPDATE SET if_params=$3`, isvNo, ifCode, sealed); err != nil {
		t.Fatal(err)
	}
}
