package server

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"codearts2api/internal/codearts"
)

// TestAdminStateReportsRefreshTokenExpiry 登录态（refresh_token）的绝对到期日必须
// 出现在 /admin/api/state 的账号行里，控制台据此提前预警。
//
// 背景：refresh_token 轮转不延长绝对寿命，约 30 天后只能重登。把它暴露出来，
// 才能在用到一半之前提醒用户，而不是等 STS 过期后才发现续不上（STS5.1806）。
func TestAdminStateReportsRefreshTokenExpiry(t *testing.T) {
	s := newAdminTestServer(t, "rt")

	exp := time.Now().Add(20 * 24 * time.Hour).Truncate(time.Second)
	payload := []byte(`{"exp":` + strconv.FormatInt(exp.Unix(), 10) + `}`)
	jwt := "aGVhZGVy." + base64.RawURLEncoding.EncodeToString(payload) + ".c2ln"

	if !s.Store.SetAccountSession("rt", &codearts.Session{
		AccessKey:      "akrt",
		SecretKey:      "skrt",
		ExpiresAt:      time.Now().Add(time.Hour), // 未过期的 STS
		RefreshToken:   jwt,
		DPoPPrivateJWK: json.RawMessage(`{"kty":"EC"}`),
		CodeVerifier:   "verifier",
	}) {
		t.Fatal("SetAccountSession 失败")
	}

	rec := adminProbeRequest(t, s, http.MethodGet, "/admin/api/state", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（body: %s）", rec.Code, rec.Body.String())
	}
	var resp struct {
		Accounts []map[string]any `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	if len(resp.Accounts) != 1 {
		t.Fatalf("应有 1 个账号，实际 %d", len(resp.Accounts))
	}
	row := resp.Accounts[0]

	got, ok := row["rt_expires_at"].(float64)
	if !ok {
		t.Fatalf("rt_expires_at 缺失，实际 %v", row["rt_expires_at"])
	}
	if int64(got) != exp.Unix() {
		t.Errorf("rt_expires_at = %d，期望 %d", int64(got), exp.Unix())
	}
	left, ok := row["rt_expires_in"].(float64)
	if !ok {
		t.Fatalf("rt_expires_in 缺失，实际 %v", row["rt_expires_in"])
	}
	if left < 19*86400 || left > 21*86400 {
		t.Errorf("rt_expires_in = %v，期望约 20 天", left)
	}
}
