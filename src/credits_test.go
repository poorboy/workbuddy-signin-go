// credits_test.go — 可用积分与最近过期时间的解析、筛选和端到端展示测试。
package main

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func futureMS(days int) int64 {
	return time.Now().Add(time.Duration(days) * 24 * time.Hour).UnixMilli()
}

func TestParseBillingTime(t *testing.T) {
	// 毫秒时间戳（数字串 / 数字 / json.Number）。
	for _, v := range []any{"1765094400000", int64(1765094400000), json.Number("1765094400000")} {
		got, ok := parseBillingTime(v)
		if !ok || got.UnixMilli() != 1765094400000 {
			t.Fatalf("parseBillingTime(%v) = %v %v", v, got, ok)
		}
	}
	// 本地时间字符串。
	got, ok := parseBillingTime("2026-12-07 12:10:01")
	if !ok || got.Format("2006-01-02 15:04:05") != "2026-12-07 12:10:01" {
		t.Fatalf("字符串时间解析失败: %v %v", got, ok)
	}
	if _, ok := parseBillingTime(""); ok {
		t.Fatal("空串不应解析出时间")
	}
	if _, ok := parseBillingTime("not-a-time"); ok {
		t.Fatal("非法字符串不应解析出时间")
	}
}

func TestFmtCreditAmount(t *testing.T) {
	cases := map[float64]string{1965.79000042: "1965.79", 100: "100", 0: "0", 70.7: "70.7", -1: "-1"}
	for in, want := range cases {
		if got := fmtCreditAmount(in); got != want {
			t.Fatalf("fmtCreditAmount(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestParseSummaryAvailable(t *testing.T) {
	body := map[string]any{"code": 0, "data": map[string]any{
		"TotalCredits": "1965.79000042",
		"Packages": []any{
			map[string]any{"PackageCode": "p1", "CycleRemainCapacity": "1965.79000042"},
		},
	}}
	if got, ok := parseSummaryAvailable(body); !ok || fmtCreditAmount(got) != "1965.79" {
		t.Fatalf("TotalCredits 解析失败: %v %v", got, ok)
	}
	// 服务端没给 TotalCredits 时按包余额汇总，跳过非正数与坏值。
	body = map[string]any{"data": map[string]any{"Packages": []any{
		map[string]any{"CycleRemainCapacity": "70.79"},
		map[string]any{"CycleRemainCapacity": "0"},
		map[string]any{"CycleRemainCapacity": "oops"},
		map[string]any{"CycleRemainCapacity": 30},
	}}}
	if got, ok := parseSummaryAvailable(body); !ok || fmtCreditAmount(got) != "100.79" {
		t.Fatalf("包余额汇总失败: %v %v", got, ok)
	}
	if _, ok := parseSummaryAvailable(map[string]any{"code": 0}); ok {
		t.Fatal("空响应不应给出可用积分")
	}
}

func TestParsePackageExpiry(t *testing.T) {
	near := futureMS(7)
	later := futureMS(30)
	past := futureMS(-3)
	body := map[string]any{"data": map[string]any{"Accounts": []any{
		// 已用完的包：即使到期时间最近也要排除。
		map[string]any{"CapacityRemainPrecise": "0", "DeductionEndTime": futureMS(1)},
		// slice 资源：客户端明确跳过。
		map[string]any{"CapacityRemainPrecise": "5", "CapacityType": 4, "DeductionEndTime": futureMS(2)},
		// 已过期的包。
		map[string]any{"CapacityRemainPrecise": "5", "DeductionEndTime": past},
		// 候选：数字时间戳。
		map[string]any{"CapacityRemainPrecise": "88.5", "DeductionEndTime": later},
		// 候选：日期字符串，且更早 → 应被选中。
		map[string]any{"CycleCapacityRemainPrecise": "70.79", "CycleEndTime": time.UnixMilli(near).Local().Format("2006-01-02 15:04:05")},
	}}}
	expire, amount := parsePackageExpiry(body, time.Now())
	if expire.IsZero() || amount != 70.79 {
		t.Fatalf("最近过期包筛选失败: %v / %v", expire, amount)
	}
	if d := time.Until(expire).Hours() / 24; d < 6 || d > 8 {
		t.Fatalf("选中的不是 7 天后的包: %.1f 天", d)
	}
	if _, a := parsePackageExpiry(map[string]any{"data": map[string]any{"Accounts": []any{map[string]any{
		"CapacityRemainPrecise": "10", "DeductionEndTime": past,
	}}}}, time.Now()); a != 0 {
		t.Fatal("只有已过期包时不应给出结果")
	}
}

func TestCreditOutputFields(t *testing.T) {
	snap := creditSnapshot{available: 1965.79, availableOK: true,
		expireAt: time.Now().Add(14 * 24 * time.Hour), expireAmount: 70.79}
	out := creditOutput(snap)
	if fmtAny(out["available_credits"]) != "1965.79" || out["available_credits_text"] != "1965.79 积分" {
		t.Fatalf("可用积分字段异常: %v", out)
	}
	if !strings.Contains(fmtAny(out["credits_expire_at"]), "约 14 天后") ||
		out["credits_expire_days"] != 14 || out["credits_expire_amount"] != "70.79 积分" {
		t.Fatalf("过期字段异常: %v", out)
	}
	if out := creditOutput(creditSnapshot{available: -1, availableOK: true}); out["available_credits_text"] != "不限" {
		t.Fatalf("不限量展示异常: %v", out)
	}
	// 明天 / 今天的边界文案。
	if out := creditOutput(creditSnapshot{expireAt: time.Now().Add(12 * time.Hour)}); !strings.Contains(fmtAny(out["credits_expire_at"]), "明天") {
		t.Fatalf("明天文案异常: %v", out)
	}
}

// 端到端：自动签到命令应把积分信息合并进唯一的 JSON 输出。
func TestAutoShowsCreditInfo(t *testing.T) {
	noRetries(t)
	expire := time.Now().Add(9 * 24 * time.Hour).UnixMilli()
	creditResponses := map[string]any{
		"/billing/meter/get-user-resource-summary": map[string]any{
			"code": 0, "data": map[string]any{"TotalCredits": "1965.79000042", "Packages": []any{}},
		},
		"/billing/meter/get-user-resource-free-packages": map[string]any{
			"code": 0, "data": map[string]any{"Accounts": []any{
				map[string]any{"CapacityRemainPrecise": "70.79", "DeductionEndTime": expire},
			}},
		},
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body any
		switch {
		case r.URL.Path == "/v2/billing/meter/checkin-activity-status":
			body = map[string]any{"today_checked_in": true, "today_credit": 100}
		case strings.HasPrefix(r.URL.Path, "/v2/activity/growth/"):
			body = mockGrowthResponse(r.URL.Path)
		default:
			body = creditResponses[r.URL.Path]
			if body == nil {
				body = map[string]any{"code": 0}
			}
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)

	oldTransport := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	setEnv(t, "WORKBUDDY_AUTH_FILE", writeSession(t, srv.URL, ""))
	setEnv(t, "WORKBUDDY_BUDGET_SECONDS", "")
	sensitiveValues = nil

	_, text := captureStdoutText(t, func() int { return runAction("auto") })
	out := parseOneLine(t, text)
	available, isNumber := out["available_credits"].(float64)
	if !isNumber || math.Abs(available-1965.79) > 0.001 || out["available_credits_text"] != "1965.79 积分" {
		t.Fatalf("stdout 缺少可用积分: %v", out)
	}
	if !strings.Contains(fmtAny(out["credits_expire_at"]), "约 9 天后") ||
		fmtAny(out["credits_expire_days"]) != "9" || out["credits_expire_amount"] != "70.79 积分" {
		t.Fatalf("stdout 缺少过期信息: %v", out)
	}
	if out["result"] != "ALREADY" || out["needs_attention"] != false {
		t.Fatalf("积分查询不应改变签到结果: %v", out)
	}
}

// 积分接口整体失败时只丢附加字段，签到结果仍然正常。
func TestCreditFailureDoesNotBreakSignin(t *testing.T) {
	noRetries(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body any
		switch {
		case r.URL.Path == "/v2/billing/meter/checkin-activity-status":
			body = map[string]any{"today_checked_in": true}
		case strings.HasPrefix(r.URL.Path, "/v2/activity/growth/"):
			body = mockGrowthResponse(r.URL.Path)
		default:
			w.WriteHeader(http.StatusInternalServerError)
			body = map[string]any{"msg": "boom"}
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	oldTransport := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	setEnv(t, "WORKBUDDY_AUTH_FILE", writeSession(t, srv.URL, ""))
	setEnv(t, "WORKBUDDY_BUDGET_SECONDS", "")
	sensitiveValues = nil

	_, text := captureStdoutText(t, func() int { return runAction("auto") })
	out := parseOneLine(t, text)
	if out["result"] != "ALREADY" {
		t.Fatalf("积分接口失败不应影响签到: %v", out)
	}
	if _, ok := out["available_credits"]; ok {
		t.Fatalf("失败的积分查询不应产出字段: %v", out)
	}
}

// 美化输出里能直接看到两行中文标签。
func TestPrettyShowsCreditRows(t *testing.T) {
	text := renderPretty(map[string]any{
		"result": "ALREADY", "report": "今日已签过",
		"available_credits_text": "1965.79 积分",
		"credits_expire_at":      "2026-12-07 12:10（约 14 天后）",
		"credits_expire_amount":  "70.79 积分",
	})
	for _, want := range []string{"可用积分", "1965.79 积分", "最近过期", "2026-12-07 12:10", "过期积分", "70.79 积分"} {
		if !strings.Contains(text, want) {
			t.Fatalf("美化输出缺少 %q：\n%s", want, text)
		}
	}
	if strings.Contains(text, "available_credits") || strings.Contains(text, "credits_expire_days") {
		t.Fatalf("美化输出泄漏了原始字段名：\n%s", text)
	}
}
