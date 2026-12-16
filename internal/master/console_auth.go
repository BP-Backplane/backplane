package master

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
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
)

var usernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,31}$`)

type consoleUser struct {
	Username string      `json:"username"`
	Role     consoleRole `json:"role"`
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

type loginWindow struct {
	until time.Time
	count int
}

// ConsoleAuth owns persistent user records and the current Master process's sessions.
type ConsoleAuth struct {
	path       string
	bootstrap  string
	mu         sync.Mutex
	accounts   map[string]consoleAccount
	sessions   map[[32]byte]*consoleSession
	attempts   map[string]loginWindow
	loginSlots chan struct{}
}

// NewConsoleAuth loads accounts or creates the first administrator. The returned path is
// set when the initial password is available in the owner-readable bootstrap file.
func NewConsoleAuth(dataDir, initialPassword string) (*ConsoleAuth, string, error) {
	if dataDir == "" {
		return nil, "", errors.New("控制台账号需要持久化目录")
	}
	a := &ConsoleAuth{
		path: filepath.Join(dataDir, "console-users.json"), bootstrap: filepath.Join(dataDir, "console-initial-password"),
		accounts: make(map[string]consoleAccount), sessions: make(map[[32]byte]*consoleSession),
		attempts: make(map[string]loginWindow), loginSlots: make(chan struct{}, 4),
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
