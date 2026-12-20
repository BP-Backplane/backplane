package master

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

type consoleRole string

const (
	roleViewer   consoleRole = "viewer"
	roleOperator consoleRole = "operator"
	roleAdmin    consoleRole = "admin"

	consoleSessionTTL = 12 * time.Hour
	// consoleRememberTTL 是登录时勾选「记住我」后的会话/ Cookie 有效期（30 天）。
	consoleRememberTTL = 30 * 24 * time.Hour
	consoleCookie      = "backplane_session"

	// apiTokenPrefix 是个人访问令牌（PAT）的固定前缀，便于与浏览器 Cookie 会话区分。
	apiTokenPrefix = "bp_pat_"
	apiTokenFile   = "api_tokens.json"
)

var usernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,31}$`)

type consoleUser struct {
	Username string      `json:"username"`
	Role     consoleRole `json:"role"`
	// AccountID 是账号的稳定生成身份（P0-01）：删除后重建同名账号获得新 ID，
	// Cookie 归属/幂等所有权绑定本字段而非用户名，历史任务绝不随用户名复用
	// 而继承给重建账号。旧记录可能为空（兼容回退按用户名匹配）。
	AccountID string `json:"account_id,omitempty"`
}

type consoleAccount struct {
	consoleUser
	Salt []byte `json:"salt"`
	Hash []byte `json:"hash"`
}

type consoleSession struct {
	consoleUser
	ctx    context.Context
	cancel context.CancelFunc
}

// apiToken 是磁盘上仅存 sha256 哈希的个人访问令牌记录（明文令牌只在创建响应中返回一次）。
type apiToken struct {
	ID        string
	Hash      [32]byte
	Name      string
	Prefix    string
	Role      consoleRole
	CreatedBy string
	CreatedAt int64
	ExpiresAt int64
	LastUsed  int64
	// Policy 为 nil 表示无限制（沿用角色 RBAC 全部能力，兼容旧令牌）；
	// 非 nil（含空结构体）表示显式受限策略。
	Policy *TokenPolicy
}

// apiTokenView 是对外输出的令牌列表条目（不含哈希/明文）。
type apiTokenView struct {
	ID        string       `json:"id"`
	Name      string       `json:"name"`
	Prefix    string       `json:"prefix"`
	Role      consoleRole  `json:"role"`
	CreatedBy string       `json:"created_by"`
	CreatedAt int64        `json:"created_at_unix"`
	ExpiresAt int64        `json:"expires_at_unix"`
	LastUsed  int64        `json:"last_used_unix"`
	Policy    *TokenPolicy `json:"policy,omitempty"`
}

func (t *apiToken) view() apiTokenView {
	return apiTokenView{ID: t.ID, Name: t.Name, Prefix: t.Prefix, Role: t.Role, CreatedBy: t.CreatedBy, CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt, LastUsed: t.LastUsed, Policy: t.Policy}
}

// apiTokenRecord 是 api_tokens.json 的落盘格式。
type apiTokenRecord struct {
	ID        string       `json:"id"`
	Name      string       `json:"name"`
	Prefix    string       `json:"prefix"`
	Hash      string       `json:"hash"`
	Role      consoleRole  `json:"role"`
	CreatedBy string       `json:"created_by"`
	CreatedAt int64        `json:"created_at_unix"`
	ExpiresAt int64        `json:"expires_at_unix"`
	LastUsed  int64        `json:"last_used_unix"`
	Policy    *TokenPolicy `json:"policy,omitempty"`
}

type loginWindow struct {
	until time.Time
	count int
}

// ConsoleAuth owns persistent user records and the current Master process's sessions.
type ConsoleAuth struct {
	path       string
	bootstrap  string
	tokenPath  string
	mu         sync.Mutex
	accounts   map[string]consoleAccount
	sessions   map[[32]byte]*consoleSession
	attempts   map[string]loginWindow
	tokens     map[[32]byte]*apiToken
	loginSlots chan struct{}
	// authRev 是授权状态（账号存续/角色/密码/令牌存续与策略）的单调修订计数
	// （P0-02/R10）：用户/角色/密码/删除与令牌创建/撤销/更新在 a.mu 下递增；
	// AuthRev 与凭据读取共用 a.mu。严格单调保证值相等的两次观测之间绝无授权
	// 状态变更（含角色降级后回降、账号删除重建等 ABA 转换）。
	authRev uint64
}

// NewConsoleAuth loads accounts or creates the first administrator. The returned path is
// set when the initial password is available in the owner-readable bootstrap file.
func NewConsoleAuth(dataDir, initialPassword string) (*ConsoleAuth, string, error) {
	if dataDir == "" {
		return nil, "", errors.New("控制台账号需要持久化目录")
	}
	a := &ConsoleAuth{
		path: filepath.Join(dataDir, "console-users.json"), bootstrap: filepath.Join(dataDir, "console-initial-password"),
		tokenPath: filepath.Join(dataDir, apiTokenFile),
		accounts:  make(map[string]consoleAccount), sessions: make(map[[32]byte]*consoleSession),
		attempts: make(map[string]loginWindow), tokens: make(map[[32]byte]*apiToken),
		loginSlots: make(chan struct{}, 4),
	}
	if err := a.loadAPITokenStore(); err != nil {
		return nil, "", err
	}
	raw, err := os.ReadFile(a.path)
	if err == nil {
		if err := json.Unmarshal(raw, &a.accounts); err != nil {
			return nil, "", fmt.Errorf("解析控制台账号: %w", err)
		}
		for name, account := range a.accounts {
			if name != account.Username || !usernamePattern.MatchString(name) || !validConsoleRole(account.Role) || len(account.Salt) != 16 || len(account.Hash) != 32 {
				return nil, "", errors.New("控制台账号文件包含无效记录")
			}
		}
		if !hasConsoleAdmin(a.accounts) {
			return nil, "", errors.New("控制台账号文件中缺少管理员")
		}
		// P0-01：升级前存量账号可能没有 AccountID（账号生成身份）。启动时迁移：
		// 为缺失账号分配稳定 ID 并立即落盘，此后 Cookie 归属/幂等所有权不再依赖
		// 可被同名复用的用户名。
		migrated := false
		for name, account := range a.accounts {
			if account.AccountID == "" {
				id, err := randomHex(8)
				if err != nil {
					return nil, "", err
				}
				account.AccountID = "acc_" + id
				a.accounts[name] = account
				migrated = true
			}
		}
		if migrated {
			if err := a.persistAccounts(a.accounts); err != nil {
				return nil, "", fmt.Errorf("迁移控制台账号身份失败: %w", err)
			}
		}
		if _, err := os.Stat(a.bootstrap); err == nil {
			return a, a.bootstrap, nil
		}
		return a, "", nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, "", err
	}
	bootstrapPath := ""
	if initialPassword == "" {
		if previous, err := os.ReadFile(a.bootstrap); err == nil {
			initialPassword = strings.TrimSpace(string(previous))
		} else if errors.Is(err, os.ErrNotExist) {
			initialPassword, err = randomHex(20)
			if err != nil {
				return nil, "", err
			}
			if err := writeFileAtomic(a.bootstrap, []byte(initialPassword+"\n")); err != nil {
				return nil, "", err
			}
		} else {
			return nil, "", err
		}
		bootstrapPath = a.bootstrap
	}
	if err := a.saveUser("admin", roleAdmin, initialPassword, true); err != nil {
		return nil, "", err
	}
	return a, bootstrapPath, nil
}

func validConsoleRole(role consoleRole) bool {
	return role == roleViewer || role == roleOperator || role == roleAdmin
}

func hasConsoleAdmin(accounts map[string]consoleAccount) bool {
	for _, account := range accounts {
		if account.Role == roleAdmin {
			return true
		}
	}
	return false
}

func consolePasswordHash(password string, salt []byte) []byte {
	hash, _ := pbkdf2.Key(sha256.New, password, salt, 600_000, 32)
	return hash
}

func setConsolePassword(account *consoleAccount, password string) error {
	if len(password) < 12 || len(password) > 256 {
		return errors.New("密码长度须为 12 至 256 字节")
	}
	account.Salt = make([]byte, 16)
	if _, err := rand.Read(account.Salt); err != nil {
		return err
	}
	account.Hash = consolePasswordHash(password, account.Salt)
	return nil
}

func (a *ConsoleAuth) persistAccounts(accounts map[string]consoleAccount) error {
	raw, err := json.MarshalIndent(accounts, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(a.path, raw)
}

func (a *ConsoleAuth) saveUser(username string, role consoleRole, password string, create bool) error {
	if !usernamePattern.MatchString(username) || !validConsoleRole(role) {
		return errors.New("用户名或角色无效")
	}
	updated := consoleAccount{consoleUser: consoleUser{Username: username, Role: role}}
	if password != "" || create {
		if err := setConsolePassword(&updated, password); err != nil {
			return err
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	old, exists := a.accounts[username]
	if create && exists {
		return errors.New("账号已存在")
	}
	if !create && !exists {
		return errors.New("账号不存在")
	}
	if len(updated.Hash) == 0 {
		updated.Hash, updated.Salt = old.Hash, old.Salt
	}
	// P0-01：账号生成身份——更新沿用旧 ID；新建（含删除后重建同名）分配新 ID。
	if exists && old.AccountID != "" {
		updated.AccountID = old.AccountID
	} else {
		id, err := randomHex(8)
		if err != nil {
			return err
		}
		updated.AccountID = "acc_" + id
	}
	return a.changeAccountLocked(username, &updated, password != "")
}

func (a *ConsoleAuth) changeOwnPassword(user consoleUser, current, password string) error {
	if len(current) > 256 {
		return errors.New("当前密码错误")
	}
	a.mu.Lock()
	old, exists := a.accounts[user.Username]
	a.mu.Unlock()
	if !exists || subtle.ConstantTimeCompare(consolePasswordHash(current, old.Salt), old.Hash) != 1 {
		return errors.New("当前密码错误")
	}
	if password == current {
		return errors.New("新密码不能与当前密码相同")
	}
	updated := old
	if err := setConsolePassword(&updated, password); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	latest, exists := a.accounts[user.Username]
	if !exists || !slices.Equal(latest.Hash, old.Hash) || latest.Role != old.Role {
		return errors.New("账号已发生变更，请重新登录")
	}
	return a.changeAccountLocked(user.Username, &updated, true)
}

func (a *ConsoleAuth) changeAccountLocked(username string, updated *consoleAccount, passwordChanged bool) error {
	accounts := maps.Clone(a.accounts)
	if updated == nil {
		if _, exists := accounts[username]; !exists {
			return errors.New("账号不存在")
		}
		delete(accounts, username)
	} else {
		accounts[username] = *updated
	}
	if !hasConsoleAdmin(accounts) {
		return errors.New("至少保留一名管理员")
	}
	if err := a.persistAccounts(accounts); err != nil {
		return errors.New("保存控制台账号失败")
	}
	if username == "admin" && (passwordChanged || updated == nil) {
		// Only remove a bootstrap password that belonged to a previously saved account.
		if _, exists := a.accounts[username]; exists {
			_ = os.Remove(a.bootstrap)
		}
	}
	a.accounts = accounts
	a.authRev++
	for token, session := range a.sessions {
		if session.Username == username {
			session.cancel()
			delete(a.sessions, token)
		}
	}
	return nil
}

func (a *ConsoleAuth) listUsers() []consoleUser {
	a.mu.Lock()
	defer a.mu.Unlock()
	users := make([]consoleUser, 0, len(a.accounts))
	for _, account := range a.accounts {
		users = append(users, account.consoleUser)
	}
	slices.SortFunc(users, func(left, right consoleUser) int { return strings.Compare(left.Username, right.Username) })
	return users
}

func (a *ConsoleAuth) allowLogin(ip string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if len(a.attempts) >= 4096 {
		for remote, window := range a.attempts {
			if now.After(window.until) {
				delete(a.attempts, remote)
			}
		}
	}
	window, known := a.attempts[ip]
	if !known && len(a.attempts) >= 4096 {
		return false
	}
	if !now.Before(window.until) {
		window = loginWindow{until: now.Add(time.Minute)}
	}
	if window.count >= 10 {
		return false
	}
	window.count++
	a.attempts[ip] = window
	return true
}

func (a *ConsoleAuth) authenticate(username, password, ip string, ttl time.Duration) (string, *consoleSession, bool) {
	select {
	case a.loginSlots <- struct{}{}:
		defer func() { <-a.loginSlots }()
	default:
		return "", nil, true
	}
	if !a.allowLogin(ip) {
		return "", nil, true
	}
	if len(password) > 256 {
		return "", nil, false
	}
	a.mu.Lock()
	account, exists := a.accounts[username]
	a.mu.Unlock()
	if !exists {
		account.Salt, account.Hash = make([]byte, 16), make([]byte, 32)
	}
	if subtle.ConstantTimeCompare(consolePasswordHash(password, account.Salt), account.Hash) != 1 || !exists {
		return "", nil, false
	}
	token, err := randomHex(32)
	if err != nil {
		return "", nil, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	latest, exists := a.accounts[username]
	if !exists || !slices.Equal(latest.Hash, account.Hash) || latest.Role != account.Role {
		return "", nil, false
	}
	for id, session := range a.sessions {
		if session.ctx.Err() != nil {
			delete(a.sessions, id)
		}
	}
	if ttl <= 0 {
		ttl = consoleSessionTTL
	}
	ctx, cancel := context.WithTimeout(context.Background(), ttl)
	session := &consoleSession{consoleUser: latest.consoleUser, ctx: ctx, cancel: cancel}
	a.sessions[sha256.Sum256([]byte(token))] = session
	delete(a.attempts, ip)
	return token, session, false
}

func (a *ConsoleAuth) session(token string) *consoleSession {
	if len(token) != 64 {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	id := sha256.Sum256([]byte(token))
	session := a.sessions[id]
	if session != nil && session.ctx.Err() != nil {
		delete(a.sessions, id)
		return nil
	}
	return session
}

func (a *ConsoleAuth) logout(token string) {
	id := sha256.Sum256([]byte(token))
	a.mu.Lock()
	defer a.mu.Unlock()
	if session := a.sessions[id]; session != nil {
		session.cancel()
		delete(a.sessions, id)
	}
}

// loadAPITokenStore 读取 <dataDir>/api_tokens.json；文件不存在视为全新安装，
// 读取/解析失败或记录无效时返回错误且不覆盖原文件。
func (a *ConsoleAuth) loadAPITokenStore() error {
	raw, err := os.ReadFile(a.tokenPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("读取 API 令牌文件: %w", err)
	}
	var file struct {
		Tokens []apiTokenRecord `json:"tokens"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return fmt.Errorf("解析 API 令牌文件: %w", err)
	}
	seen := make(map[string]bool, len(file.Tokens))
	for _, rec := range file.Tokens {
		hash, err := hex.DecodeString(rec.Hash)
		if err != nil || len(hash) != 32 || rec.ID == "" || !validConsoleRole(rec.Role) || seen[rec.ID] {
			return errors.New("API 令牌文件包含无效记录")
		}
		if err := rec.Policy.validate(); err != nil {
			return fmt.Errorf("API 令牌文件策略无效: %w", err)
		}
		seen[rec.ID] = true
		token := &apiToken{ID: rec.ID, Name: rec.Name, Prefix: rec.Prefix, Role: rec.Role, CreatedBy: rec.CreatedBy, CreatedAt: rec.CreatedAt, ExpiresAt: rec.ExpiresAt, LastUsed: rec.LastUsed, Policy: rec.Policy}
		copy(token.Hash[:], hash)
		a.tokens[token.Hash] = token
	}
	return nil
}

func (a *ConsoleAuth) persistAPITokens() error {
	tokens := make([]apiTokenRecord, 0, len(a.tokens))
	for _, token := range a.tokens {
		// Policy 必须随记录落盘：nil（无限制旧令牌）与显式空策略（全拒绝）语义不同，
		// omitempty 只在 nil 时省略键，重载后可无损还原两种形态。
		tokens = append(tokens, apiTokenRecord{ID: token.ID, Name: token.Name, Prefix: token.Prefix, Hash: hex.EncodeToString(token.Hash[:]), Role: token.Role, CreatedBy: token.CreatedBy, CreatedAt: token.CreatedAt, ExpiresAt: token.ExpiresAt, LastUsed: token.LastUsed, Policy: token.Policy})
	}
	raw, err := json.MarshalIndent(map[string]any{"tokens": tokens}, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(a.tokenPath, raw)
}

// createAPIToken 签发新的个人访问令牌；明文令牌只在返回值中出现一次。
// policy 为 nil 表示无限制（兼容旧行为）；非 nil 时写入显式受限策略。
func (a *ConsoleAuth) createAPIToken(owner, name string, role consoleRole, ttlDays int, policy *TokenPolicy) (*apiToken, string, error) {
	if !validConsoleRole(role) || strings.TrimSpace(name) == "" || len(name) > 64 || ttlDays < 0 || ttlDays > 3650 {
		return nil, "", errors.New("令牌名称、角色或有效期无效")
	}
	normalized := policy.normalize()
	if err := normalized.validate(); err != nil {
		return nil, "", err
	}
	secret, err := randomHex(32)
	if err != nil {
		return nil, "", err
	}
	id, err := randomHex(8)
	if err != nil {
		return nil, "", err
	}
	raw := apiTokenPrefix + secret
	now := time.Now().Unix()
	token := &apiToken{ID: id, Hash: sha256.Sum256([]byte(raw)), Name: strings.TrimSpace(name), Prefix: raw[:12], Role: role, CreatedBy: owner, CreatedAt: now, Policy: normalized}
	if ttlDays > 0 {
		token.ExpiresAt = now + int64(ttlDays)*24*3600
	}
	a.mu.Lock()
	a.tokens[token.Hash] = token
	a.authRev++
	err = a.persistAPITokens()
	a.mu.Unlock()
	if err != nil {
		a.mu.Lock()
		delete(a.tokens, token.Hash)
		a.authRev++
		a.mu.Unlock()
		return nil, "", errors.New("保存 API 令牌失败")
	}
	return token, raw, nil
}

func (a *ConsoleAuth) listAPITokens() []apiTokenView {
	a.mu.Lock()
	defer a.mu.Unlock()
	views := make([]apiTokenView, 0, len(a.tokens))
	for _, token := range a.tokens {
		views = append(views, token.view())
	}
	slices.SortFunc(views, func(left, right apiTokenView) int {
		if left.CreatedAt != right.CreatedAt {
			if left.CreatedAt > right.CreatedAt {
				return -1
			}
			return 1
		}
		return strings.Compare(left.ID, right.ID)
	})
	return views
}

// revokeAPIToken 按令牌 id 撤销个人访问令牌。
func (a *ConsoleAuth) revokeAPIToken(id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	for hash, token := range a.tokens {
		if token.ID == id {
			delete(a.tokens, hash)
			a.authRev++
			if err := a.persistAPITokens(); err != nil {
				return errors.New("保存 API 令牌失败")
			}
			return nil
		}
	}
	return errors.New("令牌不存在")
}

// AuthRev returns the monotonic authorization-state revision counter
// (P0-02/R10): incremented under a.mu on every user/role/password/delete and
// token create/revoke/update mutation. Dispatch authorization linearizes
// credential observations against this counter.
func (a *ConsoleAuth) AuthRev() uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.authRev
}

// tokenByIDValid 报告指定 ID 的 PAT 是否仍存在（未撤销）且未过期（任务派发前复核用）。
func (a *ConsoleAuth) tokenByIDValid(id string) bool {
	return a.tokenByID(id) != nil
}

// tokenByID 返回指定 ID 的存活令牌记录（未撤销且未过期）；不存在/已撤销/已过期
// 返回 nil。任务派发前复核用（P0-02：执行期完整授权复核需读取实时策略）。
// 返回值是锁内深拷贝快照：调用方在锁外读取 Policy 切片不会与策略变更竞争。
func (a *ConsoleAuth) tokenByID(id string) *apiToken {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, token := range a.tokens {
		if token.ID == id {
			if token.ExpiresAt != 0 && token.ExpiresAt < time.Now().Unix() {
				return nil
			}
			snapshot := *token
			if token.Policy != nil {
				snapshot.Policy = &TokenPolicy{
					Permissions: slices.Clone(token.Policy.Permissions),
					Groups:      slices.Clone(token.Policy.Groups),
					NodeIDs:     slices.Clone(token.Policy.NodeIDs),
				}
			}
			return &snapshot
		}
	}
	return nil
}

// userRole 返回用户的当前角色（任务派发前复核账号存续与角色用）。
func (a *ConsoleAuth) userRole(username string) (consoleRole, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	account, ok := a.accounts[username]
	if !ok {
		return "", false
	}
	return account.Role, true
}

// userAccountID 返回用户的稳定账号生成身份（P0-01：任务派发前复核账号未被
// 删除重建用；旧记录无 ID 时返回空串，调用方按用户名回退）。
func (a *ConsoleAuth) userAccountID(username string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	account, ok := a.accounts[username]
	if !ok {
		return "", false
	}
	return account.AccountID, true
}

// userRoleAndAccountID 在单一临界区内返回用户的当前角色与稳定账号生成身份
// （P0-02：任务派发复核必须观察到一致的角色/账号快照——分两次锁获取时，两次
// 读取之间的降级/删除重建会拼出「旧角色 + 新账号」的混合快照）。
func (a *ConsoleAuth) userRoleAndAccountID(username string) (consoleRole, string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	account, ok := a.accounts[username]
	if !ok {
		return "", "", false
	}
	return account.Role, account.AccountID, true
}

// authenticateToken 校验明文令牌：前缀 + 哈希查找 + 过期检查，
// 命中后安全更新 last_used_unix（仅内存，不阻塞磁盘 IO）。
// 返回命中的令牌记录（含策略与创建者），未命中/过期返回 nil。
func (a *ConsoleAuth) authenticateToken(raw string) *apiToken {
	if !strings.HasPrefix(raw, apiTokenPrefix) || len(raw) != len(apiTokenPrefix)+64 {
		return nil
	}
	hash := sha256.Sum256([]byte(raw))
	a.mu.Lock()
	defer a.mu.Unlock()
	token := a.tokens[hash]
	if token == nil {
		return nil
	}
	now := time.Now().Unix()
	if token.ExpiresAt != 0 && token.ExpiresAt < now {
		return nil
	}
	token.LastUsed = now
	return token
}
