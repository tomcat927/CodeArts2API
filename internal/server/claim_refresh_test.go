package server

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"codearts2api/internal/store"
)

// dailyWelfareBody 是一份「每日签到领积分」可自动领取的活动清单。
const dailyWelfareBody = `{"code":0,"message":"ok","data":{"items":[` +
	`{"campaignId":1,"title":"每日签到领1000积分","type":"USER_LOGIN",` +
	`"claimable":true,"benefitAmount":1000,"benefitUnit":"CREDIT"}]}}`

// fakeWelfareUpstream 用固定应答替换活动福利上游；claims 统计「领取」POST 次数。
func fakeWelfareUpstream(claims *int32) *http.Client {
	return &http.Client{Transport: probeRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(r.URL.Path, "/v1/ops/delivery"):
			return probeFakeResponse(r, http.StatusOK, dailyWelfareBody), nil
		case strings.Contains(r.URL.Path, "/v1/ops/claim"):
			if claims != nil {
				atomic.AddInt32(claims, 1)
			}
			return probeFakeResponse(r, http.StatusOK, `{"code":0,"message":"ok"}`), nil
		default:
			return probeFakeResponse(r, http.StatusOK, `{"code":0,"message":"ok","data":{}}`), nil
		}
	})}
}

// openClaimWindow 打开自动领取并让领取时间窗立即生效。
func openClaimWindow(s *Server) {
	s.Store.UpdateSettings(func(st *store.Settings) {
		st.AutoClaim = true
		st.ClaimAfterHour = 0
		st.ClaimAfterMinute = 0
	})
}

// TestRunDailyClaimIncludesDisabledAccount 回归：停用账号也必须照常领取每日福利，
// 否则积分耗尽的号永远领不到分、永远回不来。
func TestRunDailyClaimIncludesDisabledAccount(t *testing.T) {
	s := newAdminTestServer(t, "a", "b")
	// b 被积分耗尽自动停用（Enabled=false 且 CreditExhausted=true）
	s.Store.MarkCreditExhausted("b", "TM.00001050 积分耗尽")
	openClaimWindow(s)
	var claims int32
	s.Up.HTTP = fakeWelfareUpstream(&claims)

	s.RunDailyClaim(context.Background())

	today := time.Now().Format("2006-01-02")
	for _, id := range []string{"a", "b"} {
		a := s.Store.Account(id)
		if a.LastClaimDate != today {
			t.Errorf("账号 %s 未领取：last_claim_date=%q，期望 %q", id, a.LastClaimDate, today)
		}
	}
	if got := atomic.LoadInt32(&claims); got < 2 {
		t.Errorf("a、b 应各领一次，实际领取调用 %d 次", got)
	}
}

// TestRunDailyClaimDisabledRetryOncePerDay 停用号每天最多尝试一次：
// 今天已试过（失败不写 LastClaimDate）就不再每 5 分钟重试，避免对死号刷屏。
func TestRunDailyClaimDisabledRetryOncePerDay(t *testing.T) {
	s := newAdminTestServer(t, "a", "b")
	s.Store.MarkCreditExhausted("b", "耗尽")
	today := time.Now().Format("2006-01-02")
	// 模拟 b 今天已经尝试过一次且失败：LastClaimAt=now，LastClaimDate 仍为空
	s.Store.MarkClaimResult("b", today, false, "上次失败")
	openClaimWindow(s)
	var claims int32
	s.Up.HTTP = fakeWelfareUpstream(&claims)

	s.RunDailyClaim(context.Background())

	if b := s.Store.Account("b"); b.LastClaimDate == today {
		t.Errorf("停用号今天已尝试过，不应再领成功；last_claim_date=%q", b.LastClaimDate)
	}
	if a := s.Store.Account("a"); a.LastClaimDate != today {
		t.Errorf("启用账号 a 应正常领取，last_claim_date=%q", a.LastClaimDate)
	}
	if got := atomic.LoadInt32(&claims); got != 1 {
		t.Errorf("今天应只对 a 领 1 次，实际 %d 次", got)
	}
}

// TestRefreshAccountCreditsRevivesExhaustedDisabled 积分耗尽的停用号也要刷新积分快照：
// 领到分（额度恢复）后应自动清标记并重新启用，而不是永远停用。
func TestRefreshAccountCreditsRevivesExhaustedDisabled(t *testing.T) {
	s := newAdminTestServer(t, "a", "b")
	s.Store.MarkCreditExhausted("b", "耗尽")
	// creditBody 里 package_credit_remain=750，代表额度已恢复
	s.Up.HTTP = fakeCreditUpstream(t, http.StatusOK, creditBody, nil)

	n := s.RefreshAccountCredits(context.Background())
	if n < 2 {
		t.Errorf("应刷新 a 与 b 两个账号，实际成功 %d", n)
	}

	b := s.Store.Account("b")
	if b.CreditExhausted {
		t.Error("额度恢复后应清除 CreditExhausted")
	}
	if !b.Enabled {
		t.Error("额度恢复后应自动重新启用")
	}
	if b.CreditRefreshedAt == 0 {
		t.Error("应写入积分刷新时间")
	}
}
