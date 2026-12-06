// credits.go — 查询账号「当前可用积分」与「最近将要过期的积分」。
//
// 这里的积分是账号资源余额，和签到接口里的 total_credits（累计签到积分）不是一回事：
//   - 个人账号：/billing/meter/get-user-resource-summary 给出可用余额；
//     /billing/meter/get-user-resource-{free,paid}-packages 给出每个积分包的到期时间。
//   - 企业账号：/v2/billing/meter/get-enterprise-user-usage 给出企业额度余额。
//
// 查询是纯附加信息：失败、超时或字段缺失都只影响这两个展示字段，
// 绝不改变签到/成长中心的成功或失败判定。
package main

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// 客户端用于分页查询积分包的目录；带上 summary 里出现的包代码一起查，
// 既覆盖已有套餐，也不会漏掉客户端认识的新包。
var (
	creditFreePackageCodes = []string{
		"TCACA_code_001_PqouKr6QWV", "TCACA_code_008_cfWoLwvjU4", "TCACA_code_035_ArVxJcGDsm",
		"TCACA_code_006_DbXS0lrypC", "TCACA_code_039_KRcQj7wUat", "TCACA_code_040_mi9rCYg46x",
		"TCACA_code_007_nzdH5h4Nl0", "TCACA_code_028_NtpWi0jzXs", "TCACA_code_037_WxOD3MpI2o",
		"TCACA_code_029_6wCGEWquYy", "TCACA_code_030_BjSt89qTvr",
	}
	creditPaidPackageCodes = []string{
		"TCACA_code_002_AkiJS3ZHF5", "TCACA_code_005_maRGyrHhw1", "TCACA_code_003_FAnt7lcmRT",
		"TCACA_code_023_4xbGhMrE6q", "TCACA_code_026_BaESVICNoi", "TCACA_code_027_0FCGVA6vSa",
		"TCACA_code_043_6oIkxT7Z0S", "TCACA_code_009_0XmEQc2xOf", "TCACA_code_038_OhvqZtiPKr",
		"TCACA_code_036_lupO5WgNdG",
	}
)

// creditFields 是本轮附加的积分信息，由 runAction 在会话就绪后填充，
// emit 输出前合并。签到主流程完全不依赖它。
var creditFields map[string]any

type creditSnapshot struct {
	available    float64 // -1 表示不限量
	availableOK  bool
	expireAt     time.Time
	expireAmount float64
}

// parseBillingTime 兼容服务端两种时间形态：毫秒时间戳（数字/数字串）与
// "2026-12-07 12:10:01" 这样的本地时间字符串。解析失败返回零值与 false。
func parseBillingTime(v any) (time.Time, bool) {
	var ms float64
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		if err != nil || f <= 0 || math.IsInf(f, 0) || math.IsNaN(f) {
			return time.Time{}, false
		}
		ms = f
	case float64:
		if x <= 0 || math.IsInf(x, 0) || math.IsNaN(x) {
			return time.Time{}, false
		}
		ms = x
	case int:
		if x <= 0 {
			return time.Time{}, false
		}
		ms = float64(x)
	case int64:
		if x <= 0 {
			return time.Time{}, false
		}
		ms = float64(x)
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return time.Time{}, false
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
			ms = float64(n)
		} else {
			for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02", time.RFC3339} {
				if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
					return t, true
				}
			}
			return time.Time{}, false
		}
	default:
		return time.Time{}, false
	}
	// 大于 1e11 按毫秒（当前时间戳约 1.7e12），否则按秒。
	if ms >= 1e11 {
		return time.UnixMilli(int64(ms)), true
	}
	return time.Unix(int64(ms), 0), true
}

// fmtCreditAmount 去掉无意义的零：1965.79000042 → 1965.79，100 → 100。
func fmtCreditAmount(f float64) string {
	s := strconv.FormatFloat(f, 'f', 2, 64)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	if s == "" || s == "-" {
		return "0"
	}
	return s
}

// parseSummaryAvailable 取个人账号的可用积分：优先服务端的 TotalCredits，
// 没有时按客户端同样的口径累加各包的 CycleRemainCapacity。
func parseSummaryAvailable(body any) (float64, bool) {
	if v := dig(body, "TotalCredits"); v != nil {
		if f, ok := toFloat(v); ok && f >= 0 {
			return f, true
		}
	}
	packages, _ := dig(body, "Packages").([]any)
	total, found := 0.0, false
	for _, item := range packages {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if f, ok := toFloat(dig(m, "CycleRemainCapacity")); ok && f > 0 {
			total += f
			found = true
		}
	}
	return total, found
}

// parsePackageExpiry 在积分包列表里找「还有余额且最早到期」的那个包。
// 已用完（余额为 0）和已经过期的包不参与，否则永远只会报出最旧的过期时间。
func parsePackageExpiry(body any, now time.Time) (time.Time, float64) {
	accounts, _ := dig(body, "Accounts").([]any)
	var earliest time.Time
	var amount float64
	for _, item := range accounts {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if isIntNumber(dig(m, "CapacityType"), 4) { // 客户端跳过的 slice 资源
			continue
		}
		left := 0.0
		for _, key := range []string{"CapacityRemainPrecise", "CycleCapacityRemainPrecise", "CapacityRemain", "CycleCapacityRemain"} {
			if f, ok := toFloat(dig(m, key)); ok && f > left {
				left = f
			}
		}
		if left <= 0 {
			continue
		}
		var expire time.Time
		for _, key := range []string{"DeductionEndTime", "ExpiredTime", "CycleEndTime"} {
			if v := dig(m, key); v != nil {
				if t, ok := parseBillingTime(v); ok {
					expire = t
					break
				}
			}
		}
		if expire.IsZero() || !expire.After(now) {
			continue
		}
		if earliest.IsZero() || expire.Before(earliest) {
			earliest, amount = expire, left
		}
	}
	return earliest, amount
}

func creditSummaryPath() string { return "/billing/meter/get-user-resource-summary" }

func creditPackagePath(kind string) string {
	return "/billing/meter/get-user-resource-" + kind + "-packages"
}

// fetchCredits 只发只读请求；用 defer/recover 兜底，任何异常都当作「没取到」。
func fetchCredits(headers map[string]string, endpoint string, enterprise bool) (creditSnapshot, bool) {
	var snap creditSnapshot
	if budgetLeft() <= 12 {
		return snap, false
	}
	ok := func() (ok bool) {
		defer func() {
			if recover() != nil {
				ok = false
			}
		}()
		codes := []string{}
		if enterprise {
			code, body := post(endpoint+"/v2/billing/meter/get-enterprise-user-usage", headers,
				map[string]any{}, false)
			if code < 200 || code >= 300 || !apiSuccess(code, body) {
				return false
			}
			limit, ok1 := toFloat(dig(body, "limit_num"))
			used, ok2 := toFloat(dig(body, "used_num"))
			if !ok1 || !ok2 {
				return false
			}
			if limit < 0 { // -1 是不限量
				snap.available, snap.availableOK = -1, true
				return true
			}
			snap.available = math.Max(0, limit-used)
			snap.availableOK = true
			codes = append(codes, creditPaidPackageCodes...)
		} else {
			code, body := post(endpoint+creditSummaryPath(), headers, map[string]any{}, false)
			if code >= 200 && code < 300 && apiSuccess(code, body) {
				if available, found := parseSummaryAvailable(body); found {
					snap.available, snap.availableOK = available, true
				}
				if packages, ok := dig(body, "Packages").([]any); ok {
					for _, item := range packages {
						if m, ok := item.(map[string]any); ok {
							if v, ok := dig(m, "PackageCode").(string); ok && v != "" {
								codes = append(codes, v)
							}
						}
					}
				}
			}
			codes = append(codes, creditFreePackageCodes...)
			codes = append(codes, creditPaidPackageCodes...)
		}

		seen := map[string]bool{}
		unique := make([]string, 0, len(codes))
		for _, code := range codes {
			if code != "" && !seen[code] {
				seen[code] = true
				unique = append(unique, code)
			}
		}
		if len(unique) == 0 || budgetLeft() <= 8 {
			return snap.availableOK
		}
		payload := map[string]any{
			"PageNumber": 1, "PageSize": 200, "PackageCodes": unique,
			"Status": []int{0, 3}, "IsDisplayTotalInfo": true,
		}
		now := time.Now()
		for _, kind := range []string{"free", "paid"} {
			if budgetLeft() <= 6 {
				break
			}
			code, body := post(endpoint+creditPackagePath(kind), headers, payload, false)
			if code < 200 || code >= 300 || !apiSuccess(code, body) {
				continue
			}
			if expire, amount := parsePackageExpiry(body, now); !expire.IsZero() {
				if snap.expireAt.IsZero() || expire.Before(snap.expireAt) {
					snap.expireAt, snap.expireAmount = expire, amount
				}
			}
		}
		return snap.availableOK || !snap.expireAt.IsZero()
	}()
	if !ok {
		return creditSnapshot{}, false
	}
	return snap, true
}

// creditOutput 把快照转成输出字段；可用积分和过期时间各自独立，缺一项就少一行。
func creditOutput(snap creditSnapshot) map[string]any {
	out := map[string]any{}
	if snap.availableOK {
		out["available_credits"] = snap.available
		if snap.available < 0 {
			out["available_credits_text"] = "不限"
		} else {
			out["available_credits_text"] = fmtCreditAmount(snap.available) + " 积分"
		}
	}
	if !snap.expireAt.IsZero() {
		days := int(math.Ceil(time.Until(snap.expireAt).Hours() / 24))
		if days < 0 {
			days = 0
		}
		var suffix string
		switch {
		case days <= 0:
			suffix = "今天"
		case days == 1:
			suffix = "明天"
		default:
			suffix = fmt.Sprintf("约 %d 天后", days)
		}
		out["credits_expire_at"] = snap.expireAt.Format("2006-01-02 15:04") + "（" + suffix + "）"
		out["credits_expire_days"] = days
		out["credits_expire_amount"] = fmtCreditAmount(snap.expireAmount) + " 积分"
	}
	return out
}

// loadCreditFields 在 runAction 里调用；失败时保持 creditFields 为空。
func loadCreditFields(headers map[string]string, endpoint string, session map[string]any) {
	creditFields = nil
	enterprise := false
	if account, ok := session["account"].(map[string]any); ok {
		enterprise = truthy(account["enterpriseId"])
	}
	snap, ok := fetchCredits(headers, endpoint, enterprise)
	if !ok {
		return
	}
	creditFields = creditOutput(snap)
}
