package store

import (
	"path/filepath"
	"testing"
	"time"

	"codearts2api/internal/codearts"
)

// newScheduleStore 建一个带 n 个启用账号的空状态 store。
// 账号不带 Session：调度测试不需要凭据，也避免被 UpsertAccount 的
// 「同 UserData / 同 AK 去重」合并成一个账号。
func newScheduleStore(t *testing.T, n int) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		st.UpsertAccount(&codearts.Account{
			ID: string(rune('a' + i)), Name: string(rune('a' + i)),
			Enabled: true, Status: "ok",
		})
	}
	return st
}

// setCredit 直接改 store 内部账号的积分快照（测试专用）。
func setCredit(t *testing.T, st *Store, id string, expiring float64, refreshedAt int64) {
	t.Helper()
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, a := range st.st.Accounts {
		if a.ID == id {
			a.CreditExpiring = expiring
			a.CreditResetDate = "2026-12-31"
			a.CreditRefreshedAt = refreshedAt
			return
		}
	}
	t.Fatalf("账号 %s 不存在", id)
}

// TestNextAccountPrefersExpiringCredits 有账号带着未过期的「即将到期」额度时，
// 调度应只命中它，把额度在作废前用掉；没数据的账号照旧排在其后。
func TestNextAccountPrefersExpiringCredits(t *testing.T) {
	st := newScheduleStore(t, 2)
	setCredit(t, st, "a", 3000, time.Now().Unix())

	for i := 0; i < 4; i++ {
		if got := st.NextAccount(); got.ID != "a" {
			t.Fatalf("第 %d 次选号 = %q，期望优先命中到期积分账号 a", i+1, got.ID)
		}
	}
}

// TestNextAccountRotatesExpiringPool 到期池内多个账号按额度降序轮询，
// 而不是把流量压死在额度最大的一个上（单账号并发上限会被打满）。
func TestNextAccountRotatesExpiringPool(t *testing.T) {
	st := newScheduleStore(t, 3)
	setCredit(t, st, "a", 3000, time.Now().Unix())
	setCredit(t, st, "b", 1000, time.Now().Unix())

	want := []string{"a", "b", "a", "b"}
	for i, id := range want {
		if got := st.NextAccount(); got.ID != id {
			t.Fatalf("第 %d 次选号 = %q，期望 %q（到期池内轮询）", i+1, got.ID, id)
		}
	}
}

// TestNextAccountIgnoresStaleCreditSnapshot 快照超过 24h 没刷新成功就不再作为
// 调度依据 —— 数据可能早就变了（额度用光 / 到期已过）。
func TestNextAccountIgnoresStaleCreditSnapshot(t *testing.T) {
	st := newScheduleStore(t, 2)
	setCredit(t, st, "a", 3000, time.Now().Add(-25*time.Hour).Unix())
	setCredit(t, st, "b", 3000, time.Now().Unix())

	for i := 0; i < 3; i++ {
		if got := st.NextAccount(); got.ID != "b" {
			t.Fatalf("第 %d 次选号 = %q，期望只命中快照新鲜的 b", i+1, got.ID)
		}
	}
}

// TestNextAccountRespectsCreditPrioritySetting 关闭开关后即使快照新鲜也不改轮询。
func TestNextAccountRespectsCreditPrioritySetting(t *testing.T) {
	st := newScheduleStore(t, 2)
	setCredit(t, st, "a", 3000, time.Now().Unix())
	st.UpdateSettings(func(s *Settings) { s.CreditPriority = false })

	got := map[string]int{}
	for i := 0; i < 4; i++ {
		got[st.NextAccount().ID]++
	}
	if got["a"] != 2 || got["b"] != 2 {
		t.Errorf("关闭到期优先后应恢复普通轮询 a/b 各半，实际 %v", got)
	}
}

// TestNextAccountSkipsFailingExpiringAccount 失败中的账号不进到期池，
// 否则「优先」会变成「优先撞墙」。
func TestNextAccountSkipsFailingExpiringAccount(t *testing.T) {
	st := newScheduleStore(t, 2)
	setCredit(t, st, "a", 3000, time.Now().Unix())
	st.MarkAccountResult("a", false, "boom")

	for i := 0; i < 2; i++ {
		if got := st.NextAccount(); got.ID != "b" {
			t.Fatalf("第 %d 次选号 = %q，期望跳过失败中的到期账号 a", i+1, got.ID)
		}
	}
}

// TestNextAccountSkipsBusyExpiringAccount 到期账号在飞请求数打满单账号并发上限时
// 让溢出请求落到其他账号，而不是反复触发上游 TM.00001041 退避；
// 普通轮询路径同样跳过打满的账号（溢出请求不能原路撞回到期账号）。
func TestNextAccountSkipsBusyExpiringAccount(t *testing.T) {
	st := newScheduleStore(t, 2)
	setCredit(t, st, "a", 3000, time.Now().Unix())

	for i := 0; i < perAccountInFlight; i++ {
		st.AcquireAccount("a")
	}
	if got := st.NextAccount(); got.ID != "b" {
		t.Fatalf("在飞打满后选号 = %q，期望落到 b", got.ID)
	}
	st.ReleaseAccount("a")
	if got := st.NextAccount(); got.ID != "a" {
		t.Fatalf("腾出并发空位后选号 = %q，期望恢复优先 a", got.ID)
	}
	st.ReleaseAccount("a")
	st.ReleaseAccount("a")
}

// TestNextAccountFallsBackWhenExpiringAccountDisabled 停用 / 删除后普通池照常工作。
func TestNextAccountFallsBackWhenExpiringAccountDisabled(t *testing.T) {
	st := newScheduleStore(t, 2)
	setCredit(t, st, "a", 3000, time.Now().Unix())
	st.SetAccountEnabled("a", false)

	for i := 0; i < 2; i++ {
		if got := st.NextAccount(); got.ID != "b" {
			t.Fatalf("第 %d 次选号 = %q，期望落到 b", i+1, got.ID)
		}
	}
}

// TestSetAccountCredit 写回快照的三元组；查询失败（info=nil）不动已有数据。
func TestSetAccountCredit(t *testing.T) {
	st := newScheduleStore(t, 1)
	setCredit(t, st, "a", 3000, time.Now().Unix())

	if st.SetAccountCredit("a", nil) {
		t.Error("info=nil 应返回 false")
	}
	if got := st.Account("a"); got.CreditExpiring != 3000 {
		t.Errorf("查询失败不应改动已有快照，实际 expiring=%v", got.CreditExpiring)
	}

	before := time.Now().Unix()
	if !st.SetAccountCredit("a", &codearts.CreditInfo{Expiring: 800, ResetDate: "2026-11-30"}) {
		t.Fatal("SetAccountCredit 应返回 true")
	}
	got := st.Account("a")
	if got.CreditExpiring != 800 || got.CreditResetDate != "2026-11-30" || got.CreditRefreshedAt < before {
		t.Errorf("快照未正确写回: %+v", got)
	}
	if st.SetAccountCredit("missing", &codearts.CreditInfo{}) {
		t.Error("不存在的账号应返回 false")
	}
}

// TestNextAccountSkipsCreditExhausted 积分耗尽的账号必须被 NextAccount 跳过，
// 且 MarkCreditExhausted 同时停用它。额度恢复后 SetAccountCredit 应清标记并重新启用。
//
// 2026-12-08 线上：hw086694980251910 remaining=0 仍留在轮转内，每次命中必 400。
func TestNextAccountSkipsCreditExhausted(t *testing.T) {
	st := newScheduleStore(t, 2)
	// 把 a 标成积分耗尽
	st.MarkCreditExhausted("a", "TM.00001050 积分耗尽")
	a := st.Account("a")
	if a == nil || !a.CreditExhausted || a.Enabled {
		t.Fatalf("MarkCreditExhausted 后 a 状态不对: %+v", a)
	}
	// 连续取号，绝不应命中 a
	for i := 0; i < 6; i++ {
		got := st.NextAccount()
		if got == nil {
			t.Fatalf("第 %d 次取号返回 nil（应命中 b）", i)
		}
		if got.ID == "a" {
			t.Fatalf("第 %d 次命中了积分耗尽的 a", i)
		}
	}
}

// TestCreditExhaustedRestoredByCreditRefresh 积分恢复（如领新券）后，
// 后台刷新写回积分时应自动清标记并重新启用该账号。
func TestCreditExhaustedRestoredByCreditRefresh(t *testing.T) {
	st := newScheduleStore(t, 1)
	st.MarkCreditExhausted("a", "耗尽")
	ok := st.SetAccountCredit("a", &codearts.CreditInfo{
		Available: true, Remaining: 500, Expiring: 0, ResetDate: "2026-12-31",
	})
	if !ok {
		t.Fatal("SetAccountCredit 返回 false")
	}
	a := st.Account("a")
	if a.CreditExhausted || !a.Enabled {
		t.Fatalf("积分恢复后应清标记并启用，实际: exhausted=%v enabled=%v",
			a.CreditExhausted, a.Enabled)
	}
	if got := st.NextAccount(); got == nil || got.ID != "a" {
		t.Fatalf("恢复后应重新参与轮转，实际: %+v", got)
	}
}

// TestReviveCreditExhausted 每日解除：只恢复 CreditExhausted 账号，
// 手动停用（无耗尽标记）的账号保持停用，并返回恢复数量。
func TestReviveCreditExhausted(t *testing.T) {
	st := newScheduleStore(t, 3)
	st.MarkCreditExhausted("a", "耗尽")
	st.MarkCreditExhausted("b", "耗尽")
	st.SetAccountEnabled("c", false) // 手动停用

	if n := st.ReviveCreditExhausted(); n != 2 {
		t.Fatalf("ReviveCreditExhausted = %d，期望 2", n)
	}
	for _, id := range []string{"a", "b"} {
		a := st.Account(id)
		if a.CreditExhausted || !a.Enabled {
			t.Errorf("账号 %s 应已解除耗尽停用: exhausted=%v enabled=%v", id, a.CreditExhausted, a.Enabled)
		}
	}
	if c := st.Account("c"); c.Enabled {
		t.Error("手动停用的账号 c 不应被恢复")
	}
	// 再调用一次没有可恢复的账号，返回 0。
	if n := st.ReviveCreditExhausted(); n != 0 {
		t.Errorf("第二次 ReviveCreditExhausted = %d，期望 0", n)
	}
}
