// Package store 负责网关状态的持久化与账号池调度。
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"codearts2api/internal/codearts"
)

// APIKey 是网关对外签发的调用密钥。
type APIKey struct {
	Key       string `json:"key"`
	Name      string `json:"name"`
	Enabled   bool   `json:"enabled"`
	CreatedAt int64  `json:"created_at"`
	LastUsed  int64  `json:"last_used"`
	Requests  int64  `json:"requests"`
}

// Settings 是运行期可调参数。
type Settings struct {
	ModelAliases   map[string]string `json:"model_aliases"`
	DefaultModel   string            `json:"default_model"`
	ForceModel     string            `json:"force_model"`
	RequestTimeout int               `json:"request_timeout_sec"`
	MaxRetries     int               `json:"max_retries"`
	LogKeep        int               `json:"log_keep"`
	CORSOrigin     string            `json:"cors_origin"`
	AdminPassword  string            `json:"admin_password"`

	// AutoRefresh 允许在凭据过期且 IDE 未续期时自行用 refresh_token 续期。
	AutoRefresh bool `json:"auto_refresh"`
	// AllowCreditModels 允许调用真实消耗积分的模型。
	// 免费权益通道已于 2026-10 下线，现在**所有**模型都计费，
	// 因此关闭它等于拒绝一切上游调用（默认开启）。
	AllowCreditModels bool `json:"allow_credit_models"`
	// AllowAnonymous 允许在尚未签发任何 API 密钥时，从非本机来源匿名调用 /v1/*。
	//
	// 默认关闭：没密钥时只放行本机直连。置真等于把账号额度开放给能访问到
	// 这个端口的所有人，仅在你确定端口没有对外暴露时才开启。
	AllowAnonymous bool `json:"allow_anonymous"`

	// RateLimitEnabled 开启按密钥的自我保护型限流。
	//
	// 定位见 goal 的「非目标」：只防止失控客户端烧光积分，
	// **不**承诺密钥之间的公平配额。默认开启。
	RateLimitEnabled bool `json:"rate_limit_enabled"`
	// RateLimitQPS 是每个密钥长期允许的请求速率（令牌桶补充速率）。
	RateLimitQPS int `json:"rate_limit_qps"`
	// RateLimitBurst 是每个密钥允许的瞬时突发请求数（桶容量）。
	RateLimitBurst int `json:"rate_limit_burst"`
	// RateLimitConcurrency 是每个密钥允许的在飞请求上限；<= 0 表示不限。
	RateLimitConcurrency int `json:"rate_limit_concurrency"`
	// AutoClaim 每天自动领取运营活动福利（幂等，重复领不报错）。
	AutoClaim bool `json:"auto_claim"`
	// CreditPriority 开启「到期积分优先」调度：积分快照显示即将到期额度 > 0
	// 的健康账号先于其他账号被调度，尽量在其到期前把额度用掉。默认开启。
	CreditPriority bool `json:"credit_priority"`
	// ModerationSoftReply 决定「上游内容审核拒绝（HTTP 403 模板话术 /
	// ModelArts.81011）」时网关怎么答复客户端：
	//
	//   - true（默认）：返回一条 200 的正常回复，内容是网关注入的提示文本，
	//     说明请求未送达模型、请改写或删减可疑内容后重试。Agent 类客户端
	//     （Claude Code / OpenCode 等）把 4xx 当不可恢复错误，一次审核拒绝
	//     就会终止整个任务；软回复让对话得以继续。
	//   - false：维持旧行为，映射为 `400 invalid_request_error`。
	//
	// 两种情况下请求日志都记为「审核」分类的失败（err_class=moderation），
	// 统计口径不变；提示文本见 server 包的 moderationNotice。
	ModerationSoftReply bool `json:"moderation_soft_reply"`
	// ModerationRotateRetry 允许在审核拒绝后**换号重试**（默认开启）。
	//
	// docs/UPSTREAM.md §8 的旧结论「换号同样被拒」是 2026-11-01 对图片审核
	// （ModelArts.81011 + Input image）的单点实测；纯文本模板话术拒绝的机制
	// 未复测，可能存在账号差异或非确定性 —— 重试成本极低（至多 attempts-1 次
	// 白烧），日志的 attempts 会如实记录重试次数，线上数据足以回答「审核到底
	// 是不是确定性的」。重试仍被拒时走 ModerationSoftReply 兜底。
	ModerationRotateRetry bool `json:"moderation_rotate_retry"`
	// ClaimAfterHour / ClaimAfterMinute 是每天开始领取的本地时刻。
	// 运营活动的权益按自然日刷新，所以默认 00:05 领。
	ClaimAfterHour   int `json:"claim_after_hour"`
	ClaimAfterMinute int `json:"claim_after_minute"`
	// CreditReviveDate 是最近一次「每日解除积分耗尽停用」的本地日期（yyyy-mm-dd）。
	// 每天领取窗口打开后运行一次：把 CreditExhausted 的号清标记并重新启用，
	// 让它们在新一天额度刷新后重新参与轮转；手动停用的号不受影响。
	CreditReviveDate string `json:"credit_revive_date,omitempty"`
	// WriteBackToIDE 允许把续期结果回写 state.vscdb。
	WriteBackToIDE bool `json:"write_back_to_ide"`
	// LiveTTLSeconds 是重读 IDE 会话的缓存时长。
	LiveTTLSeconds int `json:"live_ttl_sec"`
	// UserDataDir 是 CodeArts Agent 的 User Data 目录（留空自动探测）。
	UserDataDir string `json:"user_data_dir"`
	// LoginPort 固定浏览器登录的回调端口（0 = 随机 ≥10000）。
	//
	// 远端部署时固定它，就能配一条常驻 SSH 本地转发：
	//     ssh -N -L <LoginPort>:127.0.0.1:<LoginPort> user@server
	LoginPort int `json:"login_port"`

	// 上游身份头（留空用与 26.9.902 对齐的缺省值）
	PluginName    string `json:"plugin_name"`
	PluginVersion string `json:"plugin_version"`
	IDEName       string `json:"ide_name"`
	IDEVersion    string `json:"ide_version"`
	Language      string `json:"language"`
}

// LogEntry 是一条请求日志（只记元信息，不落对话内容）。
type LogEntry struct {
	Time      int64  `json:"time"`
	Key       string `json:"key"`
	Account   string `json:"account"`
	Model     string `json:"model"`
	Stream    bool   `json:"stream"`
	Status    int    `json:"status"`
	LatencyMS int64  `json:"latency_ms"`
	PromptLen int    `json:"prompt_len"`
	OutputLen int    `json:"output_len"`
	Err       string `json:"err,omitempty"`
	// ErrClass 是错误的分类标签（apierr.Classify 的结果），成功时为空。
	// 让控制台能按「审核 / 参数 / 登录态 / 临时 / 上游」筛选，不必读错误原文。
	ErrClass string `json:"err_class,omitempty"`
	// Attempts 是本次请求实际尝试的账号数（含成功那次）。
	// >1 说明发生过换号重试；请求侧错误（审核 / 参数）恒为 1。
	Attempts int `json:"attempts,omitempty"`
}

// Stats 是累计统计。
type Stats struct {
	TotalRequests  int64 `json:"total_requests"`
	FailedRequests int64 `json:"failed_requests"`
	TotalCharsOut  int64 `json:"total_chars_out"`
	StartedAt      int64 `json:"started_at"`
}

// StateVersion 是状态文件当前的 schema 版本。
//
// 0 表示「加版本号之前的历史文件」。对 State 结构做不兼容改动时 +1，
// 并在 migrate 里补一段从旧版本升级的逻辑。Open 会拒绝读取版本高于
// 本程序的文件 —— 否则新版本写的字段会被旧程序静默丢弃。
//
// v1 → v2：新增 Settings.CreditPriority。bool 零值是 false，老文件缺字段
// 会被 unmarshal 成「关闭」，所以在迁移里显式置真 —— 该功能默认开启。
// v2 → v3：同理，新增 Settings.ModerationSoftReply（审核软失败，默认开启）。
// v3 → v4：同理，新增 Settings.ModerationRotateRetry（审核换号重试，默认开启）。
// v4 → v5：新增 Settings.CreditReviveDate（每日解除积分耗尽停用的去重日期；
// 空串即「今天还没做」，不需要在迁移里赋值，但升级一版让老程序遇到新状态文件
// 时拒绝读写，不静默丢字段）。
const StateVersion = 5

// State 是全部持久化状态。
type State struct {
	// Version 是 schema 版本（见 StateVersion）。
	Version  int                 `json:"version"`
	Accounts []*codearts.Account `json:"accounts"`
	Keys     []*APIKey           `json:"keys"`
	Settings Settings            `json:"settings"`
	Stats    Stats               `json:"stats"`
	Logs     []LogEntry          `json:"logs"`
}

// Store 是带锁的状态容器。
type Store struct {
	// mu 保护 st 里的字段（含账号指针指向的对象）。
	mu sync.RWMutex
	// saveMu 串行化落盘。
	//
	// 并发 Save 曾共用同一个 `<path>.tmp`：Windows 上直接报「文件被占用」
	// 而失败（调用方多半忽略错误 → 状态静默不落盘），Linux 上则可能把写了一半
	// 的临时文件 rename 成正式状态文件（含 refresh_token 的账号全部丢失）。
	// 因此落盘必须串行，并且临时文件名要唯一。
	saveMu sync.Mutex
	path   string
	st     *State
	rotate int
	// rotateCredit 是「到期积分池」独立的轮询下标，与普通池的 rotate 互不干扰
	// （到期池非空时普通池可以被饿着 —— 这正是该策略的目的）。
	rotateCredit int
	// inFlight 是各账号当前在飞的请求数，由请求路径 Acquire/Release 维护。
	// 只用于调度决策，不持久化 —— 进程重启后归零，重新累计。
	inFlight map[string]int
	// probeAt 记录各失败账号最近一次被选为「半开探测」的时间，避免并发请求
	// 在结果写回之前反复选中同一个坏账号。只用于调度，不持久化。
	probeAt map[string]int64
	// probeRotate 是半开探测的轮询下标，与普通池、到期积分池互不干扰。
	probeRotate int
}

// DefaultSettings 返回默认设置。
func DefaultSettings() Settings {
	return Settings{
		ModelAliases:   map[string]string{},
		DefaultModel:   codearts.DefaultModel,
		RequestTimeout: 300,
		MaxRetries:     3,
		LogKeep:        500,
		// 默认仅放行本机来源；如需局域网访问，在控制台显式配置。
		CORSOrigin:        "",
		AutoRefresh:       true,
		AllowCreditModels: true,
		// 限流默认开启并给保守值：正常单客户端（串行对话 / 轻量 Agent 循环）
		// 用不到这个量级，失控时（循环重试 / 死循环）立刻生效。
		RateLimitEnabled:     true,
		RateLimitQPS:         5,
		RateLimitBurst:       10,
		RateLimitConcurrency: 8,
		AutoClaim:            true,
		CreditPriority:       true,
		// 审核软失败默认开启：Agent 客户端把 4xx 当不可恢复错误，
		// 一次审核拒绝就终止任务；软回复让 agent 能收到提示并自行改写重试。
		ModerationSoftReply: true,
		// 审核换号重试默认开启：文本审核的账号差异 / 非确定性未复测，
		// 重试成本低，日志 attempts 足以验证旧结论是否仍然成立。
		ModerationRotateRetry: true,
		ClaimAfterHour:        0,
		ClaimAfterMinute:      5,
		WriteBackToIDE:        true,
		LiveTTLSeconds:        10,
		PluginName:            codearts.PluginName,
		PluginVersion:         codearts.PluginVersion,
		IDEName:               codearts.IDEName,
		IDEVersion:            codearts.IDEVersion,
		Language:              "zh-cn",
	}
}

// Open 载入（或初始化）状态文件。
func Open(path string) (*Store, error) {
	s := &Store{path: path, st: &State{Settings: DefaultSettings()}}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(raw, &s.st); err != nil {
			return nil, fmt.Errorf("状态文件解析失败: %w", err)
		}
		if err := s.migrate(); err != nil {
			return nil, err
		}
		s.applyDefaults()
		// 收紧已存在状态文件的权限：里面是 STS 凭据与 refresh_token。
		// 旧版本或手工拷贝来的文件可能是 0644，这里纠正一次（Windows 上只影响只读属性）。
		_ = os.Chmod(path, 0o600)
	case errors.Is(err, os.ErrNotExist):
		s.st.Version = StateVersion
		s.st.Stats.StartedAt = time.Now().Unix()
	default:
		return nil, err
	}
	return s, nil
}

// migrate 把历史状态文件升级到 StateVersion。
//
// 目前只有 v0（加版本号之前）→ v1：结构未变，仅补上 version 字段。
// 以后改结构时在这里追加 case，保证老文件能平滑升级。
func (s *Store) migrate() error {
	if s.st.Version > StateVersion {
		return fmt.Errorf("状态文件版本 %d 高于本程序支持的 %d，请升级 codearts2api",
			s.st.Version, StateVersion)
	}
	for s.st.Version < StateVersion {
		switch s.st.Version {
		case 0:
			s.st.Version = 1
		case 1:
			s.st.Settings.CreditPriority = true
			s.st.Version = 2
		case 2:
			s.st.Settings.ModerationSoftReply = true
			s.st.Version = 3
		case 3:
			s.st.Settings.ModerationRotateRetry = true
			s.st.Version = 4
		case 4:
			// v5 只新增 CreditReviveDate（去重日期），缺省空串即「今天未执行」。
			s.st.Version = 5
		default:
			return fmt.Errorf("状态文件版本 %d 无法迁移", s.st.Version)
		}
	}
	return nil
}

// legacyDefaultModels 是已不存在的旧默认模型名。
//
// 免费权益通道下线后这些名字在上游一律报 4005，启动时把它们迁移到当前默认模型。
var legacyDefaultModels = map[string]bool{
	"glm-5.3-flash":          true,
	"deepseek-v4-flash-0731": true,
	"deepseek-v4-pro-0813":   true,
}

// applyDefaults 补齐缺失 / 非法字段。
func (s *Store) applyDefaults() {
	def := DefaultSettings()
	st := &s.st.Settings
	if st.ModelAliases == nil {
		st.ModelAliases = def.ModelAliases
	}
	if st.DefaultModel == "" {
		st.DefaultModel = def.DefaultModel
	}
	// 免费权益通道下线后的老状态文件里存的还是 glm-5.3-flash 这类已不存在的模型名，
	// 启动时直接迁移到当前的默认模型。
	if legacyDefaultModels[st.DefaultModel] {
		st.DefaultModel = def.DefaultModel
	}
	// 强制模型优先级最高：它若还是死模型名，每个请求都会 404。
	if legacyDefaultModels[st.ForceModel] {
		st.ForceModel = ""
	}
	if st.RequestTimeout <= 0 {
		st.RequestTimeout = def.RequestTimeout
	}
	if st.MaxRetries <= 0 {
		st.MaxRetries = def.MaxRetries
	}
	if st.LogKeep <= 0 {
		st.LogKeep = def.LogKeep
	}
	// 限流参数留零值时用默认值：老状态文件没有这几个字段，
	// 从 DefaultSettings() 起手 unmarshal 能保住 bool，但 int 需要在这里兜底。
	if st.RateLimitQPS <= 0 {
		st.RateLimitQPS = def.RateLimitQPS
	}
	if st.RateLimitBurst <= 0 {
		st.RateLimitBurst = def.RateLimitBurst
	}
	if st.RateLimitConcurrency < 0 {
		st.RateLimitConcurrency = def.RateLimitConcurrency
	}
	if st.LiveTTLSeconds <= 0 {
		st.LiveTTLSeconds = def.LiveTTLSeconds
	}
	if st.ClaimAfterHour < 0 || st.ClaimAfterHour > 23 {
		st.ClaimAfterHour = def.ClaimAfterHour
	}
	if st.ClaimAfterMinute < 0 || st.ClaimAfterMinute > 59 {
		st.ClaimAfterMinute = def.ClaimAfterMinute
	}
	// 回调端口要么不固定（0），要么落在门户要求的区间内
	if st.LoginPort != 0 && (st.LoginPort < 10000 || st.LoginPort > 65535) {
		st.LoginPort = 0
	}
	if st.PluginName == "" {
		st.PluginName = def.PluginName
	}
	if st.PluginVersion == "" {
		st.PluginVersion = def.PluginVersion
	}
	if st.IDEName == "" {
		st.IDEName = def.IDEName
	}
	if st.IDEVersion == "" {
		st.IDEVersion = def.IDEVersion
	}
	if st.Language == "" {
		st.Language = def.Language
	}
	if st.CORSOrigin == "*" {
		// 历史状态文件里的通配符不再生效，收紧为本机来源。
		st.CORSOrigin = ""
	}
	if s.st.Stats.StartedAt == 0 {
		s.st.Stats.StartedAt = time.Now().Unix()
	}
}

// Path 返回状态文件路径。
func (s *Store) Path() string { return s.path }

// Save 原子写回状态文件。
//
// 并发安全：saveMu 保证同一时刻只有一个 goroutine 在写；临时文件名带随机后缀，
// 即使有第二个进程共享同一个状态文件也不会互相截断。
func (s *Store) Save() error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	s.mu.RLock()
	raw, err := json.MarshalIndent(s.st, "", "  ")
	s.mu.RUnlock()
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	// 目录只给本人：状态文件里是 STS 凭据与 refresh_token，别让同机其他用户
	// 通过目录遍历拿到文件名与备份。
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	// os.CreateTemp 以 0600 创建 —— 状态文件里含 STS 凭据与 refresh_token。
	f, err := os.CreateTemp(dir, filepath.Base(s.path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }() // rename 成功后这里是 no-op

	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// cloneAccount 返回账号的浅拷贝。
//
// 对外只暴露拷贝：Account 的字段（Enabled / Status / Failures / LastErr / Session…）
// 会被请求路径（MarkAccountResult）与控制台并发读写，直接把内部指针交出去
// 就是数据竞争。Session 指针可以共享 —— 会话构造完成后不再原地修改，
// 续期时是整体替换指针。
func cloneAccount(a *codearts.Account) *codearts.Account {
	if a == nil {
		return nil
	}
	cp := *a
	return &cp
}

// cloneAccounts 批量浅拷贝。
func cloneAccounts(in []*codearts.Account) []*codearts.Account {
	out := make([]*codearts.Account, len(in))
	for i, a := range in {
		out[i] = cloneAccount(a)
	}
	return out
}

// --- 账号 ---

// Accounts 返回账号快照（元素是浅拷贝，可直接并发读取）。
func (s *Store) Accounts() []*codearts.Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneAccounts(s.st.Accounts)
}

// Account 按 ID 查找账号，返回快照。
func (s *Store) Account(id string) *codearts.Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.st.Accounts {
		if a.ID == id {
			return cloneAccount(a)
		}
	}
	return nil
}

// UpsertAccount 按稳定身份键去重后写入账号。
//
// 去重顺序：UserData（桌面端 profile 目录）→ Session.DomainID（华为云账号）。
// 两者都没有时才退回「同 AccessKey」，这只对同一份尚未轮换的凭据有效。
//
// 历史教训：v0.1.7 及之前只按 UserData / AK 去重，而浏览器登录创建的账号
// UserData 为空、AK 又是每次登录都会轮换的 STS 临时凭据，于是每重登一次
// 就必然新增一条记录 —— 同一个华为账号在池里堆成 2~3 条，占满上游
// 「每账号 3 个会话」的并发额度，多份 refresh_token 还会互相作废。
//
// 入库时拷贝一份：store 拥有自己的副本，调用方之后对入参的修改不会绕过锁
// 偷偷改到 store 内部状态。
func (s *Store) UpsertAccount(a *codearts.Account) bool {
	if a == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := -1
	if key := a.IdentityKey(); key != "" {
		for i, ex := range s.st.Accounts {
			if ex.IdentityKey() == key {
				idx = i
				break
			}
		}
	}
	if idx < 0 {
		for i, ex := range s.st.Accounts {
			if ex.Session != nil && a.Session != nil &&
				ex.Session.AccessKey != "" && ex.Session.AccessKey == a.Session.AccessKey {
				idx = i
				break
			}
		}
	}
	// 宽松合并兜底：早期导入的记录可能既没 UserData 也没 domain_id —— domain_id
	// 是登录流程后来才开始抓取的，老会话在后续续期时只是原样拷贝，补不上。
	// 这样的记录身份键只能落到 AccessKey，而重登后 AK 必然轮换，必然判成新账号，
	// 旧死号成了孤儿（2026-11-27 线上：重登 hw026318765993194 后出现两条）。
	//
	// 兜底规则（宁可漏合并、不可错合并）：
	//   - 本次写入必须带 DomainID（身份本身可信）；
	//   - 候选必须是 Status==error 的死号（即便错并，损失的也只是死号）；
	//   - 候选的 Name 与本次相同，或备注里包含本次的华为用户名
	//     （用户名 >= 8 字符才做子串匹配，防止短名误命中）；
	//   - 命中多于一条视为歧义，直接放弃合并。
	if idx < 0 && a.Session != nil && !a.Session.IsPermanent() &&
		a.Session.DomainID != "" && a.Name != "" {
		match := -1
		for i, ex := range s.st.Accounts {
			if ex.Session == nil || ex.Session.IsPermanent() || ex.Session.DomainID != "" {
				continue
			}
			if ex.Status != "error" {
				continue
			}
			byName := ex.Name == a.Name
			byNote := len(a.Name) >= 8 && strings.Contains(ex.Note, a.Name)
			if !byName && !byNote {
				continue
			}
			if match >= 0 {
				match = -2
				break
			}
			match = i
		}
		if match >= 0 {
			idx = match
		}
	}
	if idx < 0 {
		s.st.Accounts = append(s.st.Accounts, cloneAccount(a))
		return true
	}

	merged := mergeAccount(s.st.Accounts[idx], a)
	s.st.Accounts[idx] = merged
	// 调用方会用 *a 的 ID 回写控制台响应，这里同步成实际保留的 ID。
	a.ID = merged.ID
	return false
}

// mergeAccount 把「本次写入」合并进「已有记录」。
//
// 保留已有记录的 ID（控制台和凭据缓存都按 ID 引用），凭据取更新的那份，
// 用户维护的字段（备注、签到记录、积分快照）在新值缺失时继承旧值。
func mergeAccount(old, in *codearts.Account) *codearts.Account {
	if old == nil {
		return cloneAccount(in)
	}
	out := cloneAccount(in)
	if out == nil {
		return cloneAccount(old)
	}
	out.ID = old.ID
	if out.Name == "" {
		out.Name = old.Name
	}
	if out.Note == "" {
		out.Note = old.Note
	}
	if out.Session == nil {
		out.Session = old.Session
	} else {
		out.Session = pickSession(old.Session, out.Session)
	}
	if out.LastClaimDate == "" {
		out.LastClaimDate = old.LastClaimDate
	}
	if out.LastClaimAt == 0 {
		out.LastClaimAt = old.LastClaimAt
	}
	if out.LastClaimErr == "" {
		out.LastClaimErr = old.LastClaimErr
	}
	if out.LastClaimMsg == "" {
		out.LastClaimMsg = old.LastClaimMsg
	}
	if out.CreditRefreshedAt == 0 {
		out.CreditExpiring = old.CreditExpiring
		out.CreditResetDate = old.CreditResetDate
		out.CreditRefreshedAt = old.CreditRefreshedAt
	}
	return out
}

// pickSession 在合并两条记录时选凭据：默认采用「本次」的新凭据，
// 但明显更旧（过期时间更早）的那份不覆盖已有凭据。
func pickSession(old, in *codearts.Session) *codearts.Session {
	if in == nil {
		return old
	}
	if old == nil {
		return in
	}
	if old.IsPermanent() || in.IsPermanent() {
		if in.IsPermanent() && !old.IsPermanent() {
			return in
		}
		if old.IsPermanent() && !in.IsPermanent() {
			return old
		}
		// 两份都是永久 AK/SK：AK 变了视为用户显式换密钥。
		if in.AccessKey != old.AccessKey {
			return in
		}
		return old
	}
	if in.ExpiresAt.After(old.ExpiresAt) {
		return in
	}
	// 过期时间相同但 AK 已轮换（续期后时钟精度可能一致）时也采用新凭据。
	if in.ExpiresAt.Equal(old.ExpiresAt) && in.AccessKey != old.AccessKey {
		return in
	}
	return old
}

// MergeDuplicates 合并账号池中 DomainID 相同的历史重复记录。
//
// 只为 v0.1.7 及之前按 AK 去重造成的存量数据做一次收敛：同一华为账号
// 只保留一条，ID 沿用池中最先出现的那条（控制台与缓存引用不变），
// 凭据取过期时间最晚的一份，备注 / 签到 / 积分快照按字段合并。
//
// 没有 DomainID 的记录不会被动（无法安全判断是否同一账号）。
// 返回合并的组数与删除的记录数。
func (s *Store) MergeDuplicates() (groups, removed int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	kept := make([]*codearts.Account, 0, len(s.st.Accounts))
	index := make(map[string]int, len(s.st.Accounts))
	mergedKeys := make(map[string]bool)
	for _, a := range s.st.Accounts {
		key := a.IdentityKey()
		if !strings.HasPrefix(key, "domain:") {
			kept = append(kept, a)
			continue
		}
		at, ok := index[key]
		if !ok {
			index[key] = len(kept)
			kept = append(kept, a)
			continue
		}
		if !mergedKeys[key] {
			mergedKeys[key] = true
			groups++
		}
		kept[at] = mergeAccount(kept[at], a)
		removed++
	}
	if removed > 0 {
		s.st.Accounts = kept
	}
	return groups, removed
}

// RemoveAccount 删除账号。
func (s *Store) RemoveAccount(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, a := range s.st.Accounts {
		if a.ID == id {
			s.st.Accounts = append(s.st.Accounts[:i], s.st.Accounts[i+1:]...)
			return true
		}
	}
	return false
}

// creditFreshTTL 是积分快照参与调度的可信时长。
//
// 快照由后台循环每 10 分钟刷新一次；超过该时长没刷成功（凭据失效、上游故障、
// 服务刚启动还没刷到）的账号不做「到期优先」，退回普通轮询。
const creditFreshTTL = 24 * time.Hour

// perAccountInFlight 是单个账号允许的并发会话数（上游约束）。
//
// 到期优先会把流量集中到少数账号，超过这个数上游直接回 TM.00001041
// （临时性错误）；选号时跳过已打满的账号，让溢出的请求落到其他账号。
const perAccountInFlight = 3

// probeGap 是同一个失败账号两次半开探测之间的最小间隔。
//
// 冷却已经决定了「失败后多久再试」，这个间隔只兜住「上次探测的请求还没
// 结束」的窗口，防止并发请求在失败结果写回之前反复撞同一个坏账号。
const probeGap = 30 * time.Second

// NextAccount 挑一个可用账号，返回快照。
//
// 调度顺序：
//  0. CreditPriority 开启时，冷却已到期的失败账号先拿一次**半开探测**（见
//     nextProbeAccount）—— 到期积分池非空会让普通池整体被饿着，失败的账号
//     因此永远等不到「回到轮转」的机会，状态会一直卡在 error（2026-11-27 线上：
//     坏号 33 小时没被探测过一次）。探测失败会重新进入更长的冷却，不会反复打扰。
//  1. CreditPriority 开启时，「积分快照（24h 内）显示即将到期额度 > 0」的健康账号
//     先行 —— 目标是在额度过期作废前把它用掉。
//  2. 其余账号轮询：跳过停用与**冷却中**的账号（冷却来自上一次失败，见
//     failureCooldown）。健康账号与「冷却刚结束、等待半开探测」的账号同等参与 ——
//     v0.1.4 及之前只要存在 Failures==0 的账号就直接返回它，于是一次网络抖动被标成
//     error 的账号永远轮不到，等于永久损失容量（2026-11-03 事故：8 个账号只剩 5 个在转）。
//     在飞已打满单账号并发上限的账号会让位给下一个候选，避免撞上游 TM.00001041。
//  3. 全部都在冷却中时兜底返回失败最少的账号，保证不会硬阻塞请求。
func (s *Store) NextAccount() *codearts.Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.st.Accounts)
	if n == 0 {
		return nil
	}
	now := time.Now().Unix()
	if s.st.Settings.CreditPriority {
		if a := s.nextProbeAccount(now); a != nil {
			return a
		}
		if a := s.nextExpiringAccount(); a != nil {
			return a
		}
	}
	// fallback 允许是冷却中的账号：全部冷却时宁可试一次也不硬阻塞。
	// free / healthy 只在「未冷却」的账号里挑，分别表示未打满与任意可用。
	var fallback, free, healthy *codearts.Account
	freeIdx, healthyIdx := 0, 0
	for i := 0; i < n; i++ {
		idx := (s.rotate + i) % n
		a := s.st.Accounts[idx]
		if !a.Enabled {
			continue
		}
		// 积分耗尽的账号：上游必然回 TM.00001050，选中它只会白打一次 400。
		// 后台积分刷新（SetAccountCredit）在额度恢复时会清掉该标记。
		if a.CreditExhausted {
			continue
		}
		if fallback == nil || a.Failures < fallback.Failures {
			fallback = a
		}
		if a.CooldownUntil > now {
			continue
		}
		if healthy == nil {
			healthy, healthyIdx = a, idx
		}
		if free == nil && s.inFlight[a.ID] < perAccountInFlight {
			free, freeIdx = a, idx
		}
	}
	if free != nil {
		s.rotate = (freeIdx + 1) % n
		return cloneAccount(free)
	}
	if healthy != nil {
		s.rotate = (healthyIdx + 1) % n
		return cloneAccount(healthy)
	}
	return cloneAccount(fallback)
}

// nextProbeAccount 挑一个「冷却已到期、该探测了」的失败账号，返回快照。
//
// 必须在持有 s.mu 时调用。没有需要探测的账号时返回 nil。
//
// 半开探测独立于普通池和到期积分池：credit_priority 开启且到期池非空时，
// NextAccount 会直接返回到期池账号，普通池整体被饿着，失败账号连一次
// 「冷却到期后重新参与轮转」的机会都拿不到。这里让到期的失败账号优先
// 拿一次请求；探测失败会按 MarkAccountResult 进入更长的冷却，成功则清掉
// failures 恢复 ok，因此不会反复打扰同一个坏账号。
func (s *Store) nextProbeAccount(now int64) *codearts.Account {
	n := len(s.st.Accounts)
	if n == 0 {
		return nil
	}
	if s.probeAt == nil {
		s.probeAt = map[string]int64{}
	}
	for i := 0; i < n; i++ {
		idx := (s.probeRotate + i) % n
		a := s.st.Accounts[idx]
		if !a.Enabled || a.Failures == 0 || a.CooldownUntil > now {
			continue
		}
		// 积分耗尽的号探测也没用（仍会 400），等积分刷新清标记再参与。
		if a.CreditExhausted {
			continue
		}
		if s.inFlight[a.ID] > 0 {
			continue
		}
		if last := s.probeAt[a.ID]; last > 0 && now-last < int64(probeGap/time.Second) {
			continue
		}
		s.probeAt[a.ID] = now
		s.probeRotate = (idx + 1) % n
		return cloneAccount(a)
	}
	return nil
}

// nextExpiringAccount 从「到期积分池」挑号，池空时返回 nil（调用方回退普通轮询）。
// 必须在持有 s.mu 时调用。
func (s *Store) nextExpiringAccount() *codearts.Account {
	now := time.Now()
	pool := make([]*codearts.Account, 0, len(s.st.Accounts))
	for _, a := range s.st.Accounts {
		if !a.Enabled || a.Failures != 0 {
			continue
		}
		// 积分耗尽的号不能进到期池（挑它必 400）。
		if a.CreditExhausted {
			continue
		}
		// 冷却中的账号连「到期积分池」也不能进：失败后的半开探测由普通轮询负责，
		// 否则到期优先会把刚失败的账号立刻重新打满流量。
		if a.CooldownUntil > now.Unix() {
			continue
		}
		if a.CreditExpiring <= 0 || a.CreditRefreshedAt <= 0 ||
			now.Sub(time.Unix(a.CreditRefreshedAt, 0)) > creditFreshTTL {
			continue
		}
		if s.inFlight[a.ID] >= perAccountInFlight {
			continue
		}
		pool = append(pool, a)
	}
	if len(pool) == 0 {
		return nil
	}
	// 到期额度大的先用；稳定排序保证额度相同时按账号清单顺序，结果可复现。
	sort.SliceStable(pool, func(i, j int) bool {
		return pool[i].CreditExpiring > pool[j].CreditExpiring
	})
	a := pool[s.rotateCredit%len(pool)]
	s.rotateCredit = (s.rotateCredit + 1) % len(pool)
	return cloneAccount(a)
}

// AcquireAccount 标记账号上的一次调用开始（在飞计数 +1）。
//
// 只有请求路径（withAccountRetry）需要计数 —— 它是并发流量的来源；
// 控制台的一次性查询短暂借用会话，不计入。
func (s *Store) AcquireAccount(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inFlight == nil {
		s.inFlight = map[string]int{}
	}
	s.inFlight[id]++
}

// ReleaseAccount 标记账号上的一次调用结束。
func (s *Store) ReleaseAccount(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := s.inFlight[id]; n <= 1 {
		delete(s.inFlight, id)
	} else {
		s.inFlight[id] = n - 1
	}
}

// SetAccountEnabled 启用 / 停用账号（在锁内修改，避免与控制台读取竞争）。
func (s *Store) SetAccountEnabled(id string, enabled bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.st.Accounts {
		if a.ID == id {
			a.Enabled = enabled
			// 手动启用等于「我认为它可用」：清掉冷却，让它重新参与轮转。
			// 失败计数保留，等到下一次成功调用自然恢复 ok（保留错误线索便于排查）。
			if enabled {
				a.CooldownUntil = 0
			}
			return true
		}
	}
	return false
}

// ClearAccountErrors 清零失败计数与错误状态。
func (s *Store) ClearAccountErrors(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.st.Accounts {
		if a.ID == id {
			a.Failures = 0
			a.Status = "ok"
			a.LastErr = ""
			a.CooldownUntil = 0
			return true
		}
	}
	return false
}

// failureCooldown 返回第 failures 次连续失败后的冷却时长。
//
// 递增退避：一次抖动只冷却 2 分钟（下一个轮次就能半开重试），
// 持续失败的账号逐步拉长到 1 小时，避免坏账号反复吃掉请求。
func failureCooldown(failures int) time.Duration {
	switch {
	case failures <= 1:
		return 2 * time.Minute
	case failures == 2:
		return 5 * time.Minute
	case failures == 3:
		return 15 * time.Minute
	default:
		return time.Hour
	}
}

// SetAccountSession 用新的会话替换账号上缓存的凭据（续期 / 跟随 IDE 时调用）。
//
// 凭据解析走的是快照，所以 Manager 拿到新会话后必须通过这里写回，
// 否则续期结果只存在于那次请求里。
func (s *Store) SetAccountSession(id string, sess *codearts.Session) bool {
	if sess == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.st.Accounts {
		if a.ID == id {
			a.Session = sess
			return true
		}
	}
	return false
}

// MarkCreditExhausted 把账号标记为「积分耗尽」并停用，使其退出轮转。
//
// 面向上游 TM.00001050 的实证：该号没额度了，选中它必然 400。这里同时置
// CreditExhausted 与 Enabled=false（双重保险，且控制台可见）。这是**可逆**的：
// 后台积分刷新循环（SetAccountCredit）一旦发现剩余额度恢复，会清掉标记，
// 运营也可在控制台手动重新启用；此外每天凌晨的 ReviveCreditExhausted 会
// 统一解除耗尽停用，让账号在新一天重新参与轮转。
func (s *Store) MarkCreditExhausted(id, note string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.st.Accounts {
		if a.ID != id {
			continue
		}
		a.CreditExhausted = true
		a.Enabled = false
		a.LastUsed = time.Now().Unix()
		if note != "" {
			a.LastErr = note
		}
		return
	}
}

// ReviveCreditExhausted 解除所有「积分耗尽」停用的账号：清掉标记并重新启用。
//
// 每天凌晨运行一次（见 server.RunDailyRevive），让前一天耗尽被停用的账号
// 在新一天重新参与轮转（华为每日签到积分 / 日额度刷新后即可恢复正常）；
// 若额度其实仍为 0，下一次请求会再被上游打回 TM.00001050 并重新停用。
// 只动 CreditExhausted 标记，**不碰**手动停用或其它原因停用的账号。
// 返回解除的账号数。
func (s *Store) ReviveCreditExhausted() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, a := range s.st.Accounts {
		if !a.CreditExhausted {
			continue
		}
		a.CreditExhausted = false
		a.Enabled = true
		a.LastErr = ""
		n++
	}
	return n
}

// MarkAccountResult 记录一次账号调用结果。
//
// 注意：note 只写入 LastErr / 清空，**永不覆盖 a.Note** —— Note 是用户设置的
// 备注（如手机号），调用结果与之无关。
func (s *Store) MarkAccountResult(id string, ok bool, note string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.st.Accounts {
		if a.ID != id {
			continue
		}
		a.LastUsed = time.Now().Unix()
		if ok {
			a.Failures = 0
			a.Status = "ok"
			a.LastErr = ""
			a.CooldownUntil = 0
		} else {
			a.Failures++
			a.Status = "error"
			a.LastErr = note
			a.CooldownUntil = time.Now().Add(failureCooldown(a.Failures)).Unix()
		}
		return
	}
}

// SetAccountNote 设置账号的用户备注（如所属手机号）。返回账号是否存在。
func (s *Store) SetAccountNote(id, note string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.st.Accounts {
		if a.ID != id {
			continue
		}
		a.Note = note
		return true
	}
	return false
}

// RenameAccount 修改账号显示名。名字不能为空。返回账号是否存在。
func (s *Store) RenameAccount(id, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.st.Accounts {
		if a.ID != id {
			continue
		}
		a.Name = name
		return true
	}
	return false
}

// MarkClaimResult 记录一次每日签到结果。
//
// ok 为真时记下日期（同一天不会重复签），失败时只记错误、不写日期，
// 这样下一轮（5 分钟后）还会重试。
func (s *Store) MarkClaimResult(id, date string, ok bool, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.st.Accounts {
		if a.ID != id {
			continue
		}
		a.LastClaimAt = time.Now().Unix()
		if ok {
			a.LastClaimDate = date
			a.LastClaimErr = ""
			a.LastClaimMsg = msg
		} else {
			a.LastClaimErr = msg
		}
		return
	}
}

// SetAccountCredit 写回账号的积分快照（后台刷新循环调用）。
//
// info 为 nil（本次查询失败）时不改动已有快照 —— 失败只是「这次没刷到」，
// 不代表到期积分消失了；快照的 24h 可信期会自然处理陈旧数据。
func (s *Store) SetAccountCredit(id string, info *codearts.CreditInfo) bool {
	if info == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.st.Accounts {
		if a.ID != id {
			continue
		}
		a.CreditExpiring = info.Expiring
		a.CreditResetDate = info.ResetDate
		a.CreditRefreshedAt = time.Now().Unix()
		// 额度恢复（如领了新券 / 活动积分到账）时解除耗尽标记并重新启用，
		// 让账号自动回到轮转，无需人工干预。只有确认有剩余额度才恢复。
		if a.CreditExhausted && info.Available && info.Remaining > 0 {
			a.CreditExhausted = false
			a.Enabled = true
			a.LastErr = ""
		}
		return true
	}
	return false
}

// --- 密钥 ---

// Keys 返回密钥快照。
func (s *Store) Keys() []*APIKey {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*APIKey, len(s.st.Keys))
	copy(out, s.st.Keys)
	return out
}

// AddKey 新增密钥。
func (s *Store) AddKey(name string) *APIKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := &APIKey{
		Key:       "sk-ca-" + codearts.RandomHex(24),
		Name:      name,
		Enabled:   true,
		CreatedAt: time.Now().Unix(),
	}
	s.st.Keys = append(s.st.Keys, k)
	return k
}

// DeleteKey 删除密钥。
func (s *Store) DeleteKey(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, k := range s.st.Keys {
		if k.Key == key {
			s.st.Keys = append(s.st.Keys[:i], s.st.Keys[i+1:]...)
			return true
		}
	}
	return false
}

// ToggleKey 启用 / 停用密钥。
func (s *Store) ToggleKey(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.st.Keys {
		if k.Key == key {
			k.Enabled = !k.Enabled
			return true
		}
	}
	return false
}

// ValidKey 校验密钥并计数。
func (s *Store) ValidKey(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.st.Keys {
		if k.Key == key && k.Enabled {
			k.LastUsed = time.Now().Unix()
			k.Requests++
			return true
		}
	}
	return false
}

// HasKeys 报告是否已签发任何密钥。
func (s *Store) HasKeys() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.st.Keys) > 0
}

// --- 设置 / 统计 / 日志 ---

// Settings 返回设置快照。
func (s *Store) Settings() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := s.st.Settings
	cp.ModelAliases = map[string]string{}
	for k, v := range s.st.Settings.ModelAliases {
		cp.ModelAliases[k] = v
	}
	return cp
}

// UpdateSettings 局部更新设置。
func (s *Store) UpdateSettings(fn func(*Settings)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.st.Settings)
}

// Stats 返回统计快照。
func (s *Store) Stats() Stats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.st.Stats
}

// Logs 返回最近的日志。
func (s *Store) Logs(limit int) []LogEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := len(s.st.Logs)
	if limit <= 0 || limit > n {
		limit = n
	}
	out := make([]LogEntry, limit)
	copy(out, s.st.Logs[n-limit:])
	return out
}

// Record 记录一次请求结果并更新统计。
func (s *Store) Record(e LogEntry, outChars int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st.Stats.TotalRequests++
	if e.Status >= 400 || e.Err != "" {
		s.st.Stats.FailedRequests++
	}
	s.st.Stats.TotalCharsOut += int64(outChars)
	s.st.Logs = append(s.st.Logs, e)
	if keep := s.st.Settings.LogKeep; keep > 0 && len(s.st.Logs) > keep {
		s.st.Logs = s.st.Logs[len(s.st.Logs)-keep:]
	}
}

// ClearLogs 清空日志。
func (s *Store) ClearLogs() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st.Logs = nil
}

// ClearStats 重置统计。
func (s *Store) ClearStats() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st.Stats = Stats{StartedAt: time.Now().Unix()}
}
