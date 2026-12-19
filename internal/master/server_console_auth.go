package master

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

type consoleUserKey struct{}

// patScopeKey 承载请求级 PAT 策略作用域（tokenPolicyScope）。
type patScopeKey struct{}

// patCredentialKey 承载命中的 PAT 记录（*apiToken，仅用于审计归因，
// 绝不含明文令牌/哈希/Authorization 头）。
type patCredentialKey struct{}

func requestConsoleUser(r *http.Request) consoleUser {
	user, _ := r.Context().Value(consoleUserKey{}).(consoleUser)
	return user
}

func requestSessionToken(r *http.Request) string {
	if cookie, err := r.Cookie(consoleCookie); err == nil {
		return cookie.Value
	}
	return ""
}

// requestBearerToken 提取 Authorization: Bearer <PAT> 中的个人访问令牌；
// 仅当令牌带 bp_pat_ 前缀时视为有效候选，其他 Bearer 值不干扰浏览器 Cookie 会话。
func requestBearerToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return ""
	}
	value := strings.TrimSpace(auth[len("Bearer "):])
	if !strings.HasPrefix(value, apiTokenPrefix) {
		return ""
	}
	return value
}

func secureConsoleRequest(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func consoleOriginAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		site := r.Header.Get("Sec-Fetch-Site")
		return site != "cross-site" && site != "same-site"
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" || !strings.EqualFold(parsed.Host, r.Host) {
		return false
	}
	if secureConsoleRequest(r) {
		return parsed.Scheme == "https"
	}
	return parsed.Scheme == "http"
}

func consoleRequiredRole(pattern string) consoleRole {
	switch pattern {
	case "GET /api/v1/auth/session", "POST /api/v1/auth/logout", "POST /api/v1/auth/password",
		"GET /api/v1/versions/inventory", "GET /api/v1/cluster/summary", "GET /api/v1/ws/events", "GET /api/v1/nodes", "GET /api/v1/nodes/{id}",
		"GET /api/v1/nodes/{id}/topology", "GET /api/v1/nodes/{id}/metrics/history", "GET /api/v1/nodes/{id}/kernel-logs",
		"GET /api/v1/nodes/{id}/ai", "GET /api/v1/ai/overview", "GET /api/v1/topology", "GET /api/v1/bmc",
		"GET /api/v1/alerts/rules", "GET /api/v1/alerts/history", "GET /api/v1/webservices/overview",
		"GET /api/v1/alerts/silences",
		"GET /api/v1/ai/endpoints", "GET /api/v1/ai/ip-stats", "GET /api/v1/ai/history", "GET /api/v1/ai/regressions",
		"GET /api/v1/nodes/{id}/webservices-targets", "GET /api/v1/nodes/{id}/webservices-metrics", "GET /api/v1/nodes/{id}/perf-analysis",
		"GET /api/v1/nodes/{id}/blueprint", "GET /api/v1/blueprints/catalog", "GET /api/v1/blueprints/item/{path...}",
		"POST /api/v1/nodes/{id}/command":
		return roleViewer
	case "POST /api/v1/inspections", "PUT /api/v1/nodes/{id}/meta", "PUT /api/v1/nodes/{id}/topology/layout",
		"POST /api/v1/alerts/history/{id}/ack",
		"POST /api/v1/alerts/silences", "POST /api/v1/alerts/silences/preview", "DELETE /api/v1/alerts/silences/{id}",
		"POST /api/v1/jobs", "POST /api/v1/jobs/{id}/cancel":
		return roleOperator
	case "GET /api/v1/jobs", "GET /api/v1/jobs/{id}", "GET /api/v1/jobs/{id}/nodes/{node_id}", "GET /api/v1/jobs/{id}/export":
		return roleViewer
	default:
		return roleAdmin
	}
}

func roleAllows(actual, required consoleRole) bool {
	return actual == roleAdmin || actual == required || (actual == roleOperator && required == roleViewer)
}

func consoleCommandRole(command protocol.CommandRequest) consoleRole {
	switch command.Action {
	case "services_snapshot", "service_logs", "disk_smart", "dmesg_logs", "dmesg_errors",
		"pkg_sources_list", "apt_sources_list", "ai_services_list", "ai_service_logs",
		"exec_targets_list", protocol.ActionPkgCheckUpdates,
		protocol.ActionNetFirewallStatus, protocol.ActionPerfDeepSnapshot, protocol.ActionRuntimeList, protocol.ActionRuntimeLogs,
		protocol.ActionWebSvcDiscover:
		return roleViewer
	case "self_refresh", "service_control", protocol.ActionRuntimeControl:
		return roleOperator
	default:
		return roleAdmin
	}
}

// patRequestDenial 集中化请求的有效授权判定：角色 RBAC ∩ PAT 策略。
// 返回 (拒绝, 原因)。cred 为 nil（Cookie 会话）或策略为 nil（无限制旧令牌）
// 时不做 PAT 层限制（仅角色 RBAC，保持既有语义）；显式受限策略下：
//   - 路由未在 patRoutePermissions 显式映射 → 默认拒绝；
//   - 映射了非空权限且策略权限集合不含该权限 → 拒绝；
//   - 映射为空串（身份/指令豁免路由）→ 放行（角色 RBAC 已把关）。
func patRequestDenial(pattern string, role consoleRole, cred *apiToken) (bool, string) {
	if !roleAllows(role, consoleRequiredRole(pattern)) {
		return true, "当前角色无权执行此操作"
	}
	if cred == nil || cred.Policy == nil {
		return false, ""
	}
	perm, mapped := patRoutePermission(pattern)
	if !mapped {
		return true, "令牌权限策略未覆盖该接口"
	}
	if perm == patRouteDenied {
		return true, "令牌权限策略未开放该接口"
	}
	if perm != "" && !cred.Policy.allowsPermission(perm) {
		return true, "令牌权限策略不包含所需权限"
	}
	return false, ""
}

func (s *Server) withConsoleAuth(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api" {
		s.mux.ServeHTTP(w, r)
		return
	}
	_, pattern := s.mux.Handler(r)
	switch pattern {
	case "POST /api/v1/enroll", "GET /api/v1/agent/connect", "POST /api/v1/agent/deregister", "GET /api/v1/health":
		s.mux.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	// Bearer PAT 请求无浏览器 Cookie 自动携带，天然免疫 CSRF，跳过 Origin 校验；
	// Cookie 会话请求仍严格校验来源。
	bearerToken := s.cfg.ConsoleAuth.authenticateToken(requestBearerToken(r))
	if bearerToken == nil && (r.Method != http.MethodGet && r.Method != http.MethodHead || strings.EqualFold(r.Header.Get("Upgrade"), "websocket")) && !consoleOriginAllowed(r) {
		writeJSONError(w, http.StatusForbidden, "请求来源与控制台地址不符")
		return
	}
	if pattern == "POST /api/v1/auth/login" {
		s.mux.ServeHTTP(w, r)
		return
	}
	var user *consoleUser
	var session *consoleSession
	var cred *apiToken
	if bearerToken != nil {
		user = &consoleUser{Username: bearerToken.CreatedBy, Role: bearerToken.Role}
		cred = bearerToken
	} else {
		session = s.cfg.ConsoleAuth.session(requestSessionToken(r))
		if session == nil {
			writeJSONError(w, http.StatusUnauthorized, "请登录 Backplane 控制台")
			return
		}
		user = &session.consoleUser
	}
	// 有效授权集中判定：角色 RBAC ∩ PAT 策略（受限令牌对未映射路由默认拒绝）。
	if denied, reason := patRequestDenial(pattern, user.Role, cred); denied {
		writeJSONError(w, http.StatusForbidden, reason)
		return
	}
	scope := tokenPolicyScope{}
	if cred != nil {
		scope.policy = cred.Policy
	}
	if patNodeScopedPatterns[pattern] {
		if id := patNodeIDFromPath(r.URL.Path); id != "" && !scopeNodeAllowed(s, id, scope) {
			writeJSONError(w, http.StatusForbidden, "令牌权限策略不包含该节点")
			return
		}
	}
	if pattern == "POST /api/v1/inspections" && cred != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
		if err == nil {
			r.Body = io.NopCloser(bytes.NewReader(body))
			var req struct {
				Group string `json:"group"`
			}
			if json.Unmarshal(body, &req) == nil && !scope.allowGroup(req.Group) {
				writeJSONError(w, http.StatusForbidden, "令牌权限策略不包含该节点分组")
				return
			}
		}
	}
	if pattern == "POST /api/v1/nodes/{id}/command" {
		// P2：多读 1 字节探测超限——超限（413）与读失败（500）必须显式拒绝，
		// 绝不把截断体当完整命令体放行；恰在限额内的请求多读返回 EOF，不受影响。
		const maxCommandBody = 256 * 1024
		body, err := io.ReadAll(io.LimitReader(r.Body, maxCommandBody+1))
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "读取远程指令请求体失败")
			return
		}
		if len(body) > maxCommandBody {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "远程指令请求体超过大小上限（256KB）")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		// P0-01 严格解析：单个 JSON 对象 + EOF（尾部数据/畸形 JSON 一律 400），
		// 中间件与 handleNodeCommand 看到完全相同的命令体，杜绝
		// "中间件解析失败=放行、handler 解码首个对象成功" 的旁路。
		// EOF 判定用第二次 Decode 必须返回 io.EOF——Decoder.More() 对尾部
		// 闭合定界符（} / ]）返回 false，会漏放 {"action":...}} 这类尾随垃圾。
		var cmd protocol.CommandRequest
		dec := json.NewDecoder(bytes.NewReader(body))
		var extra json.RawMessage
		if dec.Decode(&cmd) != nil || dec.Decode(&extra) != io.EOF {
			writeJSONError(w, http.StatusBadRequest, "远程指令请求格式无效")
			return
		}
		if !roleAllows(user.Role, consoleCommandRole(cmd)) {
			writeJSONError(w, http.StatusForbidden, "当前角色无权执行此指令")
			return
		}
		// 受限令牌动作级收敛：action=bmc_power 等价 POST /api/v1/bmc/power
		// （受限令牌 patRouteDenied），必须在分发进 handleNodeCommand 的
		// bmc_power 收敛链路之前拦截，杜绝通用指令通道旁路。
		if denied, reason := patCommandDenial(cred, cmd); denied {
			writeJSONError(w, http.StatusForbidden, reason)
			return
		}
	}
	ctx, cancel := context.WithCancel(context.WithValue(r.Context(), consoleUserKey{}, *user))
	defer cancel()
	ctx = context.WithValue(ctx, patScopeKey{}, scope)
	if cred != nil {
		ctx = context.WithValue(ctx, patCredentialKey{}, cred)
	}
	if session != nil {
		stop := context.AfterFunc(session.ctx, cancel)
		defer stop()
	}
	s.mux.ServeHTTP(w, r.WithContext(ctx))
}

func (s *Server) registerConsoleAuthRoutes() {
	s.mux.HandleFunc("GET /api/v1/auth/session", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, requestConsoleUser(r))
	})
	s.mux.HandleFunc("POST /api/v1/auth/login", s.handleConsoleLogin)
	s.mux.HandleFunc("POST /api/v1/auth/logout", func(w http.ResponseWriter, r *http.Request) {
		s.cfg.ConsoleAuth.logout(requestSessionToken(r))
		setConsoleCookie(w, r, "", -1)
		w.WriteHeader(http.StatusNoContent)
	})
	s.mux.HandleFunc("POST /api/v1/auth/password", s.handleConsolePassword)
	s.mux.HandleFunc("GET /api/v1/auth/users", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"users": s.cfg.ConsoleAuth.listUsers()})
	})
	s.mux.HandleFunc("POST /api/v1/auth/users", s.handleConsoleUserSave)
	s.mux.HandleFunc("PUT /api/v1/auth/users/{username}", s.handleConsoleUserSave)
	s.mux.HandleFunc("DELETE /api/v1/auth/users/{username}", s.handleConsoleUserDelete)
	s.mux.HandleFunc("GET /api/v1/auth/tokens", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"tokens": s.cfg.ConsoleAuth.listAPITokens()})
	})
	s.mux.HandleFunc("POST /api/v1/auth/tokens", s.handleAPITokenCreate)
	s.mux.HandleFunc("DELETE /api/v1/auth/tokens/{id}", s.handleAPITokenRevoke)
}

func setConsoleCookie(w http.ResponseWriter, r *http.Request, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: consoleCookie, Value: token, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: secureConsoleRequest(r), MaxAge: maxAge})
}

func (s *Server) handleConsoleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		// Remember 为 true 时签会长效会话（30 天），浏览器关闭后仍保持登录。
		Remember bool `json:"remember"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "账号请求格式无效")
		return
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	ttl := consoleSessionTTL
	if req.Remember {
		ttl = consoleRememberTTL
	}
	token, session, limited := s.cfg.ConsoleAuth.authenticate(strings.TrimSpace(req.Username), req.Password, ip, ttl)
	if limited {
		w.Header().Set("Retry-After", "60")
		writeJSONError(w, http.StatusTooManyRequests, "登录请求过多，请稍后重试")
		return
	}
	if session == nil {
		writeJSONError(w, http.StatusUnauthorized, "用户名或密码错误")
		return
	}
	s.cfg.ConsoleAuth.logout(requestSessionToken(r))
	setConsoleCookie(w, r, token, int(ttl.Seconds()))
	r = r.WithContext(context.WithValue(r.Context(), consoleUserKey{}, session.consoleUser))
	s.auditRecord(r, AuditCategoryOperations, "console_login", "", session.Username, AuditStatusSuccess, "控制台登录", nil)
	writeJSON(w, http.StatusOK, session.consoleUser)
}

func (s *Server) handleConsolePassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Current  string `json:"current_password"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "密码请求格式无效")
		return
	}
	user := requestConsoleUser(r)
	if err := s.cfg.ConsoleAuth.changeOwnPassword(user, req.Current, req.Password); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.auditRecord(r, AuditCategoryOperations, "console_password_change", "", user.Username, AuditStatusSuccess, "修改控制台密码", nil)
	setConsoleCookie(w, r, "", -1)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleConsoleUserSave(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string      `json:"username"`
		Role     consoleRole `json:"role"`
		Password string      `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "账号请求格式无效")
		return
	}
	username := r.PathValue("username")
	create := r.Method == http.MethodPost
	if create {
		username = strings.TrimSpace(req.Username)
	}
	if err := s.cfg.ConsoleAuth.saveUser(username, req.Role, req.Password, create); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.auditRecord(r, AuditCategoryOperations, "console_user_save", "", username, AuditStatusSuccess, "保存控制台账号", map[string]string{"role": string(req.Role)})
	writeJSON(w, http.StatusOK, consoleUser{Username: username, Role: req.Role})
}

func (s *Server) handleConsoleUserDelete(w http.ResponseWriter, r *http.Request) {
	username := r.PathValue("username")
	auth := s.cfg.ConsoleAuth
	auth.mu.Lock()
	err := auth.changeAccountLocked(username, nil, false)
	auth.mu.Unlock()
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.auditRecord(r, AuditCategoryOperations, "console_user_delete", "", username, AuditStatusSuccess, "删除控制台账号", nil)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAPITokenCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name    string       `json:"name"`
		Role    consoleRole  `json:"role"`
		TTLDays int          `json:"ttl_days"`
		Policy  *TokenPolicy `json:"policy"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "令牌请求格式无效")
		return
	}
	token, secret, err := s.cfg.ConsoleAuth.createAPIToken(requestConsoleUser(r).Username, strings.TrimSpace(req.Name), req.Role, req.TTLDays, req.Policy)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	detail := map[string]string{"name": token.Name, "role": string(token.Role)}
	if token.Policy != nil {
		detail["permissions"] = strings.Join(token.Policy.Permissions, ",")
		detail["groups"] = strings.Join(token.Policy.Groups, ",")
		detail["node_ids"] = strings.Join(token.Policy.NodeIDs, ",")
	}
	s.auditRecord(r, AuditCategoryOperations, "api_token_create", "", token.ID, AuditStatusSuccess, "创建 API 令牌", detail)
	writeJSON(w, http.StatusOK, map[string]any{"token": token.view(), "secret": secret})
}

func (s *Server) handleAPITokenRevoke(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.cfg.ConsoleAuth.revokeAPIToken(id); err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	s.auditRecord(r, AuditCategoryOperations, "api_token_revoke", "", id, AuditStatusSuccess, "撤销 API 令牌", nil)
	w.WriteHeader(http.StatusNoContent)
}
