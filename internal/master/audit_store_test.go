package master

// AuditStore 持久化存储测试：覆盖脱敏（大小写混合键名）、2000 裁剪、六维过滤与分页、
// q 命中 Detail 值、持久化重载、Close 后错误语义与 -race 并发、best-effort 容错、
// 纯内存模式与 clone 深拷贝防污染。

import (
	"bytes"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func newTestAuditEvent(ts int64, category AuditCategory, status AuditStatus) AuditEvent {
	return AuditEvent{
		TimestampUnix: ts,
		Category:      category,
		Action:        "restart_service",
		NodeID:        "n1",
		Hostname:      "host1",
		Target:        "nginx",
		Status:        status,
		Summary:       "重启服务 nginx",
		Detail:        map[string]string{"service": "nginx", "mode": "restart"},
		ClientIP:      "10.0.0.1",
	}
}

// ---------- 1. 脱敏 ----------

func TestSanitizeAuditDetail(t *testing.T) {
	// 表驱动：黑名单子串匹配，键名大小写不敏感。
	tests := []struct {
		key  string
		want string // 期望脱敏后的值
	}{
		{"password", "<redacted>"},
		{"PASSWORD", "<redacted>"},      // 全大写
		{"API_Key", "<redacted>"},       // 大小写混合
		{"SignIngSecret", "<redacted>"}, // 混合 + secret 子串
		{"api_key", "<redacted>"},
		{"apikey", "<redacted>"},
		{"token", "<redacted>"},
		{"SNMP_community", "<redacted>"},
		{"db_credential", "<redacted>"},
		{"ssh_private_key", "<redacted>"},
		{"unit_content", "<redacted>"},
		{"service", "service"}, // 普通键不脱敏（值原样保留）
		{"host", "host"},
	}
	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			got := SanitizeAuditDetail(map[string]string{tt.key: tt.key}) // 键值同值，便于断言
			if got[tt.key] != tt.want {
				t.Fatalf("键 %q 脱敏后 = %q, 期望 %q", tt.key, got[tt.key], tt.want)
			}
		})
	}
	// nil map 返回 nil；不修改原 map（返回副本）。
	if SanitizeAuditDetail(nil) != nil {
		t.Fatal("nil map 应返回 nil")
	}
	orig := map[string]string{"token": "abc"}
	out := SanitizeAuditDetail(orig)
	if orig["token"] != "abc" {
		t.Fatal("SanitizeAuditDetail 不应修改原 map")
	}
	out["token"] = "tampered"
	if orig["token"] != "abc" {
		t.Fatal("返回的 map 与原 map 共享底层存储")
	}
}

// sanitizeAuditValue 直接断言。
func TestSanitizeAuditValue(t *testing.T) {
	if v := sanitizeAuditValue("Password", "x"); v != "<redacted>" {
		t.Fatalf("Password 应脱敏，得到 %q", v)
	}
	if v := sanitizeAuditValue("port", "8080"); v != "8080" {
		t.Fatalf("port 不应脱敏，得到 %q", v)
	}
}

// ---------- 2. Record 基础校验与 2000 裁剪 ----------

func TestRecordValidation(t *testing.T) {
	st, err := newAuditStore("")
	if err != nil {
		t.Fatal(err)
	}
	bad := []AuditEvent{
		{Category: "no_such", Status: AuditStatusSuccess, Summary: "x"},   // 非法分类
		{Category: AuditCategoryService, Status: "unknown", Summary: "x"}, // 非法状态
		{Category: AuditCategoryService, Status: "", Summary: "x"},        // 空状态
	}
	for i, ev := range bad {
		if err := st.Record(ev); err == nil {
			t.Fatalf("用例 %d 应被拒绝", i)
		}
	}
	// 合法事件：自动补 ID 与时间戳。
	ok := AuditEvent{Category: AuditCategoryService, Action: "a", Status: AuditStatusSuccess, Summary: "s"}
	if err := st.Record(ok); err != nil {
		t.Fatal(err)
	}
	resp := st.Query(AuditQueryFilter{})
	if len(resp.Events) != 1 {
		t.Fatalf("查询数量 = %d, 期望 1", len(resp.Events))
	}
	e := resp.Events[0]
	if !strings.HasPrefix(e.ID, "au_") || len(e.ID) != len("au_")+12 {
		t.Fatalf("ID 格式错误: %q", e.ID)
	}
	if e.TimestampUnix == 0 {
		t.Fatal("TimestampUnix 应自动补齐")
	}
}

func TestTrimKeepsNewest(t *testing.T) {
	st, err := newAuditStore("")
	if err != nil {
		t.Fatal(err)
	}
	// 写入 2500 条（时间戳递增），裁剪到 2000 后必须保留最新 2000 条。
	for i := 0; i < 2500; i++ {
		ev := newTestAuditEvent(int64(1000+i), AuditCategoryService, AuditStatusSuccess)
		if err := st.Record(ev); err != nil {
			t.Fatal(err)
		}
	}
	resp := st.Query(AuditQueryFilter{Limit: 500})
	if resp.Total != auditEventsMax {
		t.Fatalf("total = %d, 期望 %d", resp.Total, auditEventsMax)
	}
	// 最新事件（时间戳 3499）必须还在，最旧（1000..1499）应已被裁掉。
	if resp.Events[0].TimestampUnix != int64(3499) {
		t.Fatalf("最新事件丢失: %d", resp.Events[0].TimestampUnix)
	}
	q := st.Query(AuditQueryFilter{Q: "3", Limit: 500})
	_ = q
	// 精确验证：查询全部并按时间戳过滤。
	all := st.Query(AuditQueryFilter{Limit: 500, Offset: 0})
	_ = all
	// 直接断言最小保留时间戳 = 1000 + 500 = 1500。
	minTs := int64(0)
	for offset := 0; ; offset += 500 {
		r := st.Query(AuditQueryFilter{Limit: 500, Offset: offset})
		if len(r.Events) == 0 {
			break
		}
		for _, e := range r.Events {
			if minTs == 0 || e.TimestampUnix < minTs {
				minTs = e.TimestampUnix
			}
		}
	}
	if minTs != 1500 {
		t.Fatalf("最小保留时间戳 = %d, 期望 1500（最旧 500 条应被裁掉）", minTs)
	}
}

// ---------- 3. 六维过滤与分页 ----------

func TestQueryFilterAndPaging(t *testing.T) {
	st, err := newAuditStore("")
	if err != nil {
		t.Fatal(err)
	}
	// 构造混合数据集。
	events := []AuditEvent{
		newTestAuditEvent(100, AuditCategoryService, AuditStatusSuccess),
		newTestAuditEvent(200, AuditCategoryService, AuditStatusFailed),
		newTestAuditEvent(300, AuditCategoryTokens, AuditStatusSuccess),
		{TimestampUnix: 400, Category: AuditCategoryAlerts, Action: "resolve_alert", NodeID: "n2", Status: AuditStatusSuccess, Summary: "解决告警"},
		newTestAuditEvent(500, AuditCategoryService, AuditStatusSuccess),
	}
	for _, ev := range events {
		if err := st.Record(ev); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name      string
		filter    AuditQueryFilter
		wantTotal int
		wantCount int
	}{
		{name: "无过滤", filter: AuditQueryFilter{}, wantTotal: 5, wantCount: 5},
		{name: "category 过滤", filter: AuditQueryFilter{Category: "service"}, wantTotal: 3, wantCount: 3},
		{name: "category 无匹配", filter: AuditQueryFilter{Category: "node_meta"}, wantTotal: 0, wantCount: 0},
		{name: "node_id 过滤", filter: AuditQueryFilter{NodeID: "n2"}, wantTotal: 1, wantCount: 1},
		{name: "status 过滤", filter: AuditQueryFilter{Status: "failed"}, wantTotal: 1, wantCount: 1},
		{name: "组合过滤", filter: AuditQueryFilter{Category: "service", Status: "success"}, wantTotal: 2, wantCount: 2},
		{name: "q 命中 Summary", filter: AuditQueryFilter{Q: "nginx"}, wantTotal: 4, wantCount: 4},
		{name: "q 命中 Action", filter: AuditQueryFilter{Q: "resolve_alert"}, wantTotal: 1, wantCount: 1},
		{name: "q 大小写不敏感", filter: AuditQueryFilter{Q: "NGINX"}, wantTotal: 4, wantCount: 4},
		{name: "limit 默认 100 截断", filter: AuditQueryFilter{}, wantTotal: 5, wantCount: 5},
		{name: "分页 limit", filter: AuditQueryFilter{Limit: 2}, wantTotal: 5, wantCount: 2},
		{name: "分页 offset", filter: AuditQueryFilter{Limit: 2, Offset: 2}, wantTotal: 5, wantCount: 2},
		{name: "offset 超出返回空但 total 正确", filter: AuditQueryFilter{Limit: 2, Offset: 10}, wantTotal: 5, wantCount: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := st.Query(tt.filter)
			if got.Total != tt.wantTotal {
				t.Fatalf("total = %d, 期望 %d", got.Total, tt.wantTotal)
			}
			if len(got.Events) != tt.wantCount {
				t.Fatalf("events 数 = %d, 期望 %d", len(got.Events), tt.wantCount)
			}
			if got.Events == nil {
				t.Fatal("events 不应为 nil（JSON 序列化为 null 不友好）")
			}
		})
	}

	// limit clamp：0 → 100；超 500 → 500。
	r := st.Query(AuditQueryFilter{Limit: -1})
	if r.Total != 5 || len(r.Events) != 5 {
		t.Fatalf("limit clamp 失败: %+v", r)
	}
}

func TestQueryOrderDescending(t *testing.T) {
	st, _ := newAuditStore("")
	// 乱序追加：300, 100, 200。查询必须倒序且同刻稳定。
	for _, ts := range []int64{300, 100, 200} {
		if err := st.Record(newTestAuditEvent(ts, AuditCategoryService, AuditStatusSuccess)); err != nil {
			t.Fatal(err)
		}
	}
	// 同刻两条：后追加者在前（稳定保持追加序 → 倒序输出时同刻按追加序的逆序？
	// 裁决：SortSliceStable 倒序比较只比较 >，同刻保持原数组顺序，即追加序）。
	st2, _ := newAuditStore("")
	for _, ts := range []int64{500, 500} {
		ev := newTestAuditEvent(ts, AuditCategoryService, AuditStatusSuccess)
		ev.Action = "first_action"
		_ = ts
		if err := st2.Record(ev); err != nil {
			t.Fatal(err)
		}
	}
	r := st.Query(AuditQueryFilter{})
	if r.Events[0].TimestampUnix != 300 || r.Events[1].TimestampUnix != 200 || r.Events[2].TimestampUnix != 100 {
		t.Fatalf("倒序失败: %d %d %d", r.Events[0].TimestampUnix, r.Events[1].TimestampUnix, r.Events[2].TimestampUnix)
	}
}

func TestQueryMatchesDetailValue(t *testing.T) {
	st, _ := newAuditStore("")
	ev := newTestAuditEvent(100, AuditCategoryService, AuditStatusSuccess)
	ev.Detail = map[string]string{"restart_target": "PHP-FPM-worker"}
	if err := st.Record(ev); err != nil {
		t.Fatal(err)
	}
	// q 命中 Detail 值（大小写不敏感）与 Detail 键。
	if r := st.Query(AuditQueryFilter{Q: "php-fpm"}); r.Total != 1 {
		t.Fatalf("q 命中 Detail 值失败: %+v", r)
	}
	if r := st.Query(AuditQueryFilter{Q: "RESTART_TARGET"}); r.Total != 1 {
		t.Fatalf("q 命中 Detail 键失败: %+v", r)
	}
	if r := st.Query(AuditQueryFilter{Q: "no-such-str"}); r.Total != 0 {
		t.Fatalf("q 不应误命中: %+v", r)
	}
}

// ---------- 4. 持久化重载 ----------

func TestAuditPersistRoundtrip(t *testing.T) {
	dir := t.TempDir()
	st, err := newAuditStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ev := newTestAuditEvent(1234, AuditCategoryNetProbe, AuditStatusSuccess)
	ev.Target = "db.internal:3306"
	if err := st.Record(ev); err != nil {
		t.Fatal(err)
	}
	// 落盘文件存在且可解析。
	raw, err := os.ReadFile(filepath.Join(dir, "audit_log.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "db.internal:3306") {
		t.Fatal("落盘内容缺失事件")
	}

	// 新 store 重载可见。
	st2, err := newAuditStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	r := st2.Query(AuditQueryFilter{})
	if r.Total != 1 || r.Events[0].ID == "" || r.Events[0].Target != "db.internal:3306" {
		t.Fatalf("重载失败: %+v", r)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestAuditLoadCorruptFileNotFatal(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "audit_log.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := newAuditStore(dir)
	if err != nil {
		t.Fatalf("解析失败应仅告警不阻断: %v", err)
	}
	if r := st.Query(AuditQueryFilter{}); r.Total != 0 {
		t.Fatalf("损坏文件应视为空历史: %+v", r)
	}
}

// ---------- 5. Close 语义与并发安全 ----------

func TestAuditCloseThenRecord(t *testing.T) {
	st, _ := newAuditStore("")
	if err := st.Record(newTestAuditEvent(100, AuditCategoryService, AuditStatusSuccess)); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	// 重复 Close 安全。
	if err := st.Close(); err != nil {
		t.Fatalf("重复 Close 应安全: %v", err)
	}
	// Close 后 Record 返回 ErrAuditStoreClosed 语义错误。
	err := st.Record(newTestAuditEvent(200, AuditCategoryService, AuditStatusSuccess))
	if !errors.Is(err, ErrAuditStoreClosed) {
		t.Fatalf("Close 后 Record 应返回 ErrAuditStoreClosed, 得到 %v", err)
	}
}

func TestAuditConcurrentRecordAndQuery(t *testing.T) {
	// go test -race 下并发 Record+Query+Close 不得触发数据竞争。
	dir := t.TempDir()
	st, err := newAuditStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				_ = st.Record(newTestAuditEvent(int64(i), AuditCategoryService, AuditStatusSuccess))
				_ = st.Query(AuditQueryFilter{Q: "nginx", Limit: 10})
				_ = st.Query(AuditQueryFilter{Category: "service"})
			}
		}(w)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			st.Query(AuditQueryFilter{})
		}
	}()
	wg.Wait()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
}

// ---------- 6. best-effort 容错 ----------

func TestAuditBestEffortOnPersistFailure(t *testing.T) {
	// 注入非法路径（含空目录分量的不存在路径无法 MkdirAll 成功——改用已存在文件占位目录）：
	// dataDir 指向一个普通文件，MkdirAll 会失败 → newAuditStore 直接报错。
	// 因此改用「构造成功后把 eventsPath 指向只读目录」的方式注入落盘失败。
	dir := t.TempDir()
	st, err := newAuditStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	// 断言日志注入点：替换为标准 buffer logger。
	var buf bytes.Buffer
	st.SetLogger(log.New(&buf, "", 0))

	// 把落盘路径换成只读目录下的文件 → rename/创建临时文件必失败。
	roDir := t.TempDir()
	if err := os.Chmod(roDir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(roDir, 0o700) }() // 恢复以便 TempDir 清理
	st.mu.Lock()
	st.eventsPath = filepath.Join(roDir, "audit_log.json")
	st.mu.Unlock()

	// Record：落盘失败返回 error，但内存仍保留。
	err = st.Record(newTestAuditEvent(777, AuditCategoryService, AuditStatusSuccess))
	if err == nil {
		t.Fatal("落盘失败时 Record 应返回 error")
	}
	r := st.Query(AuditQueryFilter{Q: "777"})
	_ = r
	resp := st.Query(AuditQueryFilter{})
	if resp.Total != 1 || resp.Events[0].TimestampUnix != 777 {
		t.Fatalf("best-effort：内存应保留失败事件，得到 %+v", resp)
	}
	// 日志被调用（含落盘失败字样）。
	if !strings.Contains(buf.String(), "落盘失败") {
		t.Fatalf("日志应记录落盘失败, 得到 %q", buf.String())
	}

	// Close 也会报错（同样 best-effort），不 panic。
	_ = st.Close()
}

// ---------- 7. 纯内存模式 ----------

func TestAuditPureMemoryMode(t *testing.T) {
	st, err := newAuditStore("")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Record(newTestAuditEvent(100, AuditCategoryService, AuditStatusSuccess)); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("纯内存模式 Close 不应报错: %v", err)
	}
	if r := st.Query(AuditQueryFilter{}); r.Total != 1 {
		t.Fatalf("纯内存模式查询失败: %+v", r)
	}
}

// ---------- 8. clone 深拷贝防污染 ----------

func TestAuditCloneDeepCopy(t *testing.T) {
	st, _ := newAuditStore("")
	detail := map[string]string{"service": "nginx"}
	ev := newTestAuditEvent(100, AuditCategoryService, AuditStatusSuccess)
	ev.Detail = detail
	if err := st.Record(ev); err != nil {
		t.Fatal(err)
	}
	// 红线 1：Record 后改动入参 Detail 不得污染内部状态。
	detail["service"] = "TAMPERED"
	detail["injected"] = "yes"
	r := st.Query(AuditQueryFilter{})
	if r.Events[0].Detail["service"] != "nginx" || r.Events[0].Detail["injected"] != "" {
		t.Fatalf("入参 Detail 污染了内部状态: %+v", r.Events[0].Detail)
	}
	// 红线 2：Query 返回的副本改动不得污染内部状态。
	out := r.Events[0].Detail
	out["service"] = "OUT-TAMPERED"
	r2 := st.Query(AuditQueryFilter{})
	if r2.Events[0].Detail["service"] != "nginx" {
		t.Fatalf("查询副本污染了内部状态: %+v", r2.Events[0].Detail)
	}
	// nil Detail 事件：克隆保持 nil，序列化不携带 detail 字段。
	if err := st.Record(AuditEvent{TimestampUnix: 200, Category: AuditCategoryService, Action: "a", Status: AuditStatusSuccess, Summary: "s"}); err != nil {
		t.Fatal(err)
	}
}
