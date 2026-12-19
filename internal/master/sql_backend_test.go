package master

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// ---------------------------------------------------------------------------
// In-memory stub SQL engine (test-only driver) supporting the statement set
// emitted by sql_backend.go for the postgres dialect: CREATE TABLE IF NOT
// EXISTS, INSERT ... ON CONFLICT, DELETE FROM [WHERE ...], and SELECT with
// optional WHERE/ORDER BY. Failure injection is keyed per table.
// ---------------------------------------------------------------------------

type stubTable struct {
	cols    []string
	rows    [][]any
	autoSeq int64
}

type stubDB struct {
	mu        sync.Mutex
	tables    map[string]*stubTable
	failExec  map[string]error
	failQuery map[string]error
	iterErr   map[string]error
}

func newStubDB() *stubDB {
	return &stubDB{
		tables:    make(map[string]*stubTable),
		failExec:  make(map[string]error),
		failQuery: make(map[string]error),
		iterErr:   make(map[string]error),
	}
}

func (d *stubDB) connector() driver.Connector { return stubConnector{db: d} }

type stubConnector struct{ db *stubDB }

func (c stubConnector) Connect(ctx context.Context) (driver.Conn, error) {
	return &stubConn{db: c.db}, nil
}
func (c stubConnector) Driver() driver.Driver { return stubDriverImpl{} }

type stubDriverImpl struct{}

func (stubDriverImpl) Open(name string) (driver.Conn, error) {
	return nil, fmt.Errorf("stub: use Connector, name=%q", name)
}

type stubConn struct{ db *stubDB }

func (c *stubConn) Prepare(query string) (driver.Stmt, error) {
	return &stubStmt{db: c.db, query: query}, nil
}
func (c *stubConn) Close() error              { return nil }
func (c *stubConn) Begin() (driver.Tx, error) { return c.db.beginTx(), nil }

// beginTx snapshots all tables so Rollback can restore the pre-BEGIN state.
func (d *stubDB) beginTx() *stubTxImpl {
	d.mu.Lock()
	defer d.mu.Unlock()
	snap := make(map[string]*stubTable, len(d.tables))
	for name, tbl := range d.tables {
		rows := make([][]any, len(tbl.rows))
		for i, row := range tbl.rows {
			rows[i] = append([]any(nil), row...)
		}
		snap[name] = &stubTable{cols: append([]string(nil), tbl.cols...), rows: rows, autoSeq: tbl.autoSeq}
	}
	return &stubTxImpl{db: d, snap: snap}
}

type stubTxImpl struct {
	db   *stubDB
	snap map[string]*stubTable
}

func (tx *stubTxImpl) Commit() error { return nil }

func (tx *stubTxImpl) Rollback() error {
	tx.db.mu.Lock()
	defer tx.db.mu.Unlock()
	for name, tbl := range tx.snap {
		tx.db.tables[name] = tbl
	}
	return nil
}

type stubStmt struct {
	db    *stubDB
	query string
}

func (s *stubStmt) Close() error  { return nil }
func (s *stubStmt) NumInput() int { return -1 }

func (s *stubStmt) Exec(args []driver.Value) (driver.Result, error) {
	q := normalizeSQL(s.query)
	upper := strings.ToUpper(q)
	switch {
	case strings.HasPrefix(upper, "CREATE TABLE"):
		return s.db.execCreate(q)
	case strings.HasPrefix(upper, "INSERT"):
		return s.db.execInsert(q, args)
	case strings.HasPrefix(upper, "DELETE"):
		return s.db.execDelete(q, args)
	default:
		return nil, fmt.Errorf("stub: unsupported exec %q", q)
	}
}

func (s *stubStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.db.execQuery(normalizeSQL(s.query), args)
}

type stubResultImpl struct{ affected int64 }

func (r stubResultImpl) LastInsertId() (int64, error) { return 0, nil }
func (r stubResultImpl) RowsAffected() (int64, error) { return r.affected, nil }

type stubRows struct {
	cols []string
	vals [][]any
	err  error
	pos  int
}

func (r *stubRows) Columns() []string { return r.cols }
func (r *stubRows) Close() error      { return nil }
func (r *stubRows) Next(dest []driver.Value) error {
	if r.pos >= len(r.vals) {
		if r.err != nil {
			return r.err
		}
		return io.EOF
	}
	for i := range dest {
		dest[i] = r.vals[r.pos][i]
	}
	r.pos++
	return nil
}

func normalizeSQL(q string) string { return strings.Join(strings.Fields(q), " ") }

func matchingParen(s string, open int) int {
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return len(s) - 1
}

func firstQuotedIdent(s string) string {
	if m := regexp.MustCompile(`"([^"]+)"`).FindStringSubmatch(s); m != nil {
		return m[1]
	}
	if m := regexp.MustCompile("`([^`]+)`").FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

func splitIdentList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		out = append(out, strings.Trim(p, "\"`"))
	}
	return out
}

func splitTopLevel(s string, sep byte) []string {
	var parts []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
		case sep:
			if depth == 0 {
				parts = append(parts, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	parts = append(parts, strings.TrimSpace(s[start:]))
	return parts
}

func colIndex(cols []string, name string) int {
	for i, c := range cols {
		if c == name {
			return i
		}
	}
	return -1
}

func (d *stubDB) failFor(kind, table string) error {
	if kind == "exec" {
		return d.failExec[table]
	}
	return d.failQuery[table]
}

func (d *stubDB) setFailExec(table string, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err == nil {
		delete(d.failExec, table)
	} else {
		d.failExec[table] = err
	}
}

func (d *stubDB) clearFailExec(table string) { d.setFailExec(table, nil) }

func (d *stubDB) setFailQuery(table string, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err == nil {
		delete(d.failQuery, table)
	} else {
		d.failQuery[table] = err
	}
}

func (d *stubDB) clearFailQuery(table string) { d.setFailQuery(table, nil) }

func (d *stubDB) setIterErr(table string, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err == nil {
		delete(d.iterErr, table)
	} else {
		d.iterErr[table] = err
	}
}

func (d *stubDB) clearIterErr(table string) { d.setIterErr(table, nil) }

func (d *stubDB) execCreate(q string) (driver.Result, error) {
	name := firstQuotedIdent(q)
	if name == "" {
		return nil, errors.New("stub: CREATE TABLE without table name")
	}
	open := strings.Index(q, "(")
	close := strings.LastIndex(q, ")")
	cols := []string{}
	if open >= 0 && close > open {
		for _, part := range splitTopLevel(q[open+1:close], ',') {
			fields := strings.Fields(part)
			if len(fields) == 0 {
				continue
			}
			c := strings.Trim(fields[0], "\"`")
			upper := strings.ToUpper(c)
			if upper == "PRIMARY" || upper == "UNIQUE" || upper == "KEY" || upper == "CONSTRAINT" || upper == "FOREIGN" {
				continue
			}
			cols = append(cols, c)
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.tables[name]; !ok {
		d.tables[name] = &stubTable{cols: cols}
	}
	return stubResultImpl{}, nil
}

func normalizeArg(v driver.Value) any {
	switch x := v.(type) {
	case int:
		return int64(x)
	case uint64:
		return int64(x)
	case float32:
		return float64(x)
	default:
		return v
	}
}

func (d *stubDB) execInsert(q string, args []driver.Value) (driver.Result, error) {
	const prefix = "INSERT INTO "
	rest := q[len(prefix):]
	name := firstQuotedIdent(rest)
	if name == "" {
		return nil, errors.New("stub: bad INSERT")
	}
	colOpen := strings.Index(rest, "(")
	colClose := matchingParen(rest, colOpen)
	cols := splitIdentList(rest[colOpen+1 : colClose])
	valuesPart := rest[colClose+1:]
	vUp := strings.ToUpper(valuesPart)
	vi := strings.Index(vUp, "VALUES (")
	if vi < 0 {
		return nil, errors.New("stub: INSERT without VALUES")
	}
	// ON CONFLICT columns
	var conflict []string
	if ci := strings.Index(vUp, "ON CONFLICT ("); ci >= 0 {
		cp := valuesPart[ci+len("ON CONFLICT "):]
		op := strings.Index(cp, "(")
		ce := matchingParen(cp, op)
		conflict = splitIdentList(cp[op+1 : ce])
	}
	norm := make([]any, len(args))
	for i, a := range args {
		norm[i] = normalizeArg(a)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.failFor("exec", name); err != nil {
		return nil, err
	}
	tbl := d.tables[name]
	if tbl == nil {
		return nil, fmt.Errorf("stub: unknown table %q", name)
	}
	row := make([]any, len(tbl.cols))
	for i, c := range cols {
		idx := colIndex(tbl.cols, c)
		if idx < 0 || i >= len(norm) {
			return nil, fmt.Errorf("stub: INSERT column %q mismatch", c)
		}
		row[idx] = norm[i]
	}
	for i, c := range tbl.cols {
		if row[i] == nil && c == "seq_id" {
			tbl.autoSeq++
			row[i] = tbl.autoSeq
		}
	}
	if len(conflict) > 0 {
		cIdx := make([]int, len(conflict))
		for i, c := range conflict {
			cIdx[i] = colIndex(tbl.cols, c)
		}
		for _, existing := range tbl.rows {
			match := true
			for _, ci := range cIdx {
				if !valueEqual(existing[ci], row[ci]) {
					match = false
					break
				}
			}
			if match {
				for i, c := range tbl.cols {
					if containsStr(conflict, c) {
						continue
					}
					if row[i] != nil {
						existing[i] = row[i]
					}
				}
				return stubResultImpl{affected: 1}, nil
			}
		}
	}
	tbl.rows = append(tbl.rows, row)
	return stubResultImpl{affected: 1}, nil
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

var limitRe = regexp.MustCompile(`LIMIT (\d+)`)

func (d *stubDB) execDelete(q string, args []driver.Value) (driver.Result, error) {
	const prefix = "DELETE FROM "
	rest := q[len(prefix):]
	name := firstQuotedIdent(rest)
	if name == "" {
		return nil, errors.New("stub: bad DELETE")
	}
	where := ""
	if wi := strings.Index(strings.ToUpper(rest), " WHERE "); wi >= 0 {
		where = rest[wi+len(" WHERE "):]
	}
	norm := make([]any, len(args))
	for i, a := range args {
		norm[i] = normalizeArg(a)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.failFor("exec", name); err != nil {
		return nil, err
	}
	tbl := d.tables[name]
	if tbl == nil {
		return nil, fmt.Errorf("stub: unknown table %q", name)
	}

	// Kernel-log prune: keep the newest N rows for the node, delete the rest.
	if strings.Contains(where, "NOT IN (SELECT seq_id FROM (SELECT seq_id FROM") {
		limit := 100000
		if m := limitRe.FindStringSubmatch(q); m != nil {
			limit, _ = strconv.Atoi(m[1])
		}
		if len(norm) == 0 {
			return nil, errors.New("stub: kernel prune without node id")
		}
		nodeID := fmt.Sprint(norm[0])
		niIdx := colIndex(tbl.cols, "node_id")
		sqIdx := colIndex(tbl.cols, "seq_id")
		var kept []int
		var removed []int
		for ri, row := range tbl.rows {
			if fmt.Sprint(row[niIdx]) == nodeID {
				kept = append(kept, ri)
			}
		}
		sort.SliceStable(kept, func(i, j int) bool {
			return valueCmp(tbl.rows[kept[i]][sqIdx], tbl.rows[kept[j]][sqIdx]) > 0
		})
		keepSet := make(map[int]bool, limit)
		for _, ri := range kept {
			if len(keepSet) < limit {
				keepSet[ri] = true
			} else {
				removed = append(removed, ri)
			}
		}
		applyRowRemoval(tbl, removed)
		return stubResultImpl{affected: int64(len(removed))}, nil
	}

	if strings.TrimSpace(where) == "" {
		n := len(tbl.rows)
		tbl.rows = nil
		return stubResultImpl{affected: int64(n)}, nil
	}
	p := &sqlWhereParser{toks: tokenizeWhere(where), tbl: tbl, args: norm}
	pred := p.parseExpr()
	var removed []int
	for ri, row := range tbl.rows {
		if pred(row) {
			removed = append(removed, ri)
		}
	}
	applyRowRemoval(tbl, removed)
	return stubResultImpl{affected: int64(len(removed))}, nil
}

func applyRowRemoval(tbl *stubTable, removed []int) {
	if len(removed) == 0 {
		return
	}
	drop := make(map[int]bool, len(removed))
	for _, ri := range removed {
		drop[ri] = true
	}
	kept := make([][]any, 0, len(tbl.rows)-len(removed))
	for ri, row := range tbl.rows {
		if !drop[ri] {
			kept = append(kept, row)
		}
	}
	tbl.rows = kept
}

func (d *stubDB) execQuery(q string, args []driver.Value) (driver.Rows, error) {
	from := strings.Index(q, " FROM ")
	if from < 0 {
		return nil, errors.New("stub: bad SELECT")
	}
	selPart := strings.TrimSpace(q[len("SELECT "):from])
	rest := q[from+len(" FROM "):]
	name := firstQuotedIdent(rest)
	if name == "" {
		return nil, errors.New("stub: SELECT without table")
	}
	norm := make([]any, len(args))
	for i, a := range args {
		norm[i] = normalizeArg(a)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.failFor("query", name); err != nil {
		return nil, err
	}
	tbl := d.tables[name]
	if tbl == nil {
		return nil, fmt.Errorf("stub: unknown table %q", name)
	}
	if strings.HasPrefix(strings.ToUpper(selPart), "COUNT(") {
		return &stubRows{cols: []string{"count"}, vals: [][]any{{int64(len(tbl.rows))}}}, nil
	}
	cols := splitIdentList(selPart)
	if selPart == "*" {
		cols = nil
	}
	where := ""
	orderCol := ""
	orderDesc := false
	if wi := strings.Index(strings.ToUpper(rest), " WHERE "); wi >= 0 {
		after := rest[wi+len(" WHERE "):]
		if oi := strings.Index(strings.ToUpper(after), " ORDER BY "); oi >= 0 {
			where = after[:oi]
			ord := strings.Fields(after[oi+len(" ORDER BY "):])
			if len(ord) > 0 {
				orderCol = strings.Trim(ord[0], "\"`")
				if len(ord) > 1 && strings.EqualFold(ord[1], "DESC") {
					orderDesc = true
				}
			}
		} else {
			where = after
		}
	}
	idxs := make([]int, 0, len(tbl.rows))
	for ri := range tbl.rows {
		idxs = append(idxs, ri)
	}
	if strings.TrimSpace(where) != "" {
		p := &sqlWhereParser{toks: tokenizeWhere(where), tbl: tbl, args: norm}
		pred := p.parseExpr()
		var kept []int
		for _, ri := range idxs {
			if pred(tbl.rows[ri]) {
				kept = append(kept, ri)
			}
		}
		idxs = kept
	}
	if orderCol != "" {
		ci := colIndex(tbl.cols, orderCol)
		if ci >= 0 {
			sort.SliceStable(idxs, func(i, j int) bool {
				c := valueCmp(tbl.rows[idxs[i]][ci], tbl.rows[idxs[j]][ci])
				if orderDesc {
					return c > 0
				}
				return c < 0
			})
		}
	}
	outCols := cols
	if len(outCols) == 0 {
		outCols = tbl.cols
	}
	vals := make([][]any, 0, len(idxs))
	for _, ri := range idxs {
		row := tbl.rows[ri]
		out := make([]any, len(outCols))
		for i, c := range outCols {
			ci := colIndex(tbl.cols, c)
			if ci >= 0 {
				out[i] = row[ci]
			}
		}
		vals = append(vals, out)
	}
	rows := &stubRows{cols: outCols, vals: vals}
	if e := d.iterErr[name]; e != nil {
		if len(vals) > 1 {
			vals = vals[:len(vals)/2]
			rows.vals = vals
		}
		rows.err = e
	}
	return rows, nil
}

// ---- WHERE clause evaluation ---------------------------------------------

type sqlWhereParser struct {
	toks []string
	pos  int
	tbl  *stubTable
	args []any
}

func (p *sqlWhereParser) peek() string {
	if p.pos < len(p.toks) {
		return p.toks[p.pos]
	}
	return ""
}

func (p *sqlWhereParser) next() string {
	t := p.peek()
	p.pos++
	return t
}

func (p *sqlWhereParser) parseExpr() func([]any) bool {
	left := p.parseTerm()
	for strings.EqualFold(p.peek(), "OR") {
		p.next()
		right := p.parseTerm()
		l, r := left, right
		left = func(row []any) bool { return l(row) || r(row) }
	}
	return left
}

func (p *sqlWhereParser) parseTerm() func([]any) bool {
	left := p.parseFactor()
	for strings.EqualFold(p.peek(), "AND") {
		p.next()
		right := p.parseFactor()
		l, r := left, right
		left = func(row []any) bool { return l(row) && r(row) }
	}
	return left
}

func (p *sqlWhereParser) parseFactor() func([]any) bool {
	t := p.peek()
	if t == "(" {
		p.next()
		inner := p.parseExpr()
		if p.peek() == ")" {
			p.next()
		}
		return inner
	}
	ident := strings.Trim(p.next(), "\"`")
	op := p.next()
	valTok := p.next()
	var val any
	if strings.HasPrefix(valTok, "$") {
		n, _ := strconv.Atoi(valTok[1:])
		if n >= 1 && n <= len(p.args) {
			val = p.args[n-1]
		}
	} else if f, err := strconv.ParseFloat(valTok, 64); err == nil {
		val = f
	} else {
		val = strings.Trim(valTok, "'")
	}
	ci := colIndex(p.tbl.cols, ident)
	switch op {
	case "=":
		return func(row []any) bool { return ci >= 0 && valueEqual(row[ci], val) }
	case "<":
		return func(row []any) bool { return ci >= 0 && valueCmp(row[ci], val) < 0 }
	case ">":
		return func(row []any) bool { return ci >= 0 && valueCmp(row[ci], val) > 0 }
	case "<=":
		return func(row []any) bool { return ci >= 0 && valueCmp(row[ci], val) <= 0 }
	case ">=":
		return func(row []any) bool { return ci >= 0 && valueCmp(row[ci], val) >= 0 }
	}
	return func([]any) bool { return true }
}

func tokenizeWhere(s string) []string {
	isWord := func(c byte) bool {
		return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
	}
	var toks []string
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n':
			i++
		case c == '(' || c == ')':
			toks = append(toks, string(c))
			i++
		case c == '"' || c == '`':
			j := i + 1
			for j < len(s) && s[j] != c {
				j++
			}
			toks = append(toks, s[i:min(j+1, len(s))])
			i = j + 1
		case c == '$':
			j := i + 1
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			toks = append(toks, s[i:j])
			i = j
		case isWord(c):
			j := i
			for j < len(s) && isWord(s[j]) {
				j++
			}
			toks = append(toks, s[i:j])
			i = j
		case c == '<' || c == '>' || c == '=':
			if i+1 < len(s) && ((s[i] == '<' && s[i+1] == '=') || (s[i] == '>' && s[i+1] == '=') || (s[i] == '<' && s[i+1] == '>') || (s[i] == '!' && s[i+1] == '=')) {
				toks = append(toks, s[i:i+2])
				i += 2
				continue
			}
			toks = append(toks, string(c))
			i++
		default:
			i++
		}
	}
	return toks
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case float64:
		return x, true
	case uint64:
		return float64(x), true
	case string:
		if f, err := strconv.ParseFloat(x, 64); err == nil {
			return f, true
		}
	}
	return 0, false
}

func valueEqual(a, b any) bool {
	af, aok := toFloat(a)
	bf, bok := toFloat(b)
	if aok && bok {
		return af == bf
	}
	return fmt.Sprint(a) == fmt.Sprint(b)
}

func valueCmp(a, b any) int {
	af, aok := toFloat(a)
	bf, bok := toFloat(b)
	if aok && bok {
		switch {
		case af < bf:
			return -1
		case af > bf:
			return 1
		default:
			return 0
		}
	}
	return strings.Compare(fmt.Sprint(a), fmt.Sprint(b))
}

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

func newStubSQLRepo(db *stubDB) *sqlRepo {
	return &sqlRepo{db: sql.OpenDB(db.connector()), driver: "postgres"}
}

func newStubSQLStore(t *testing.T, db *stubDB, retention RetentionConfig) *SQLStore {
	t.Helper()
	st, err := NewSQLStore(newStubSQLRepo(db), retention, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("NewSQLStore: %v", err)
	}
	return st
}

func mustHeartbeat(t *testing.T, st Store, nodeID string, ts int64) {
	t.Helper()
	if err := st.UpdateHeartbeat(nodeID, protocol.HeartbeatPayload{
		TimestampUnix: ts,
		CPUUsagePct:   float64(ts % 97),
		MemUsedBytes:  1 << 30,
		Load1:         0.1, Load5: 0.1, Load15: 0.1,
	}); err != nil {
		t.Fatalf("UpdateHeartbeat(%s): %v", nodeID, err)
	}
}

// ---------------------------------------------------------------------------
// P1-09: concurrent heartbeats, metadata, topology, layout, and deletion must
// not race; after Close the reloaded SQL state matches the latest committed
// in-memory node state.
// ---------------------------------------------------------------------------

func TestSQLP109ConcurrentNodeSnapshots(t *testing.T) {
	db := newStubDB()
	st := newStubSQLStore(t, db, RetentionConfig{MetricsHours: 168})
	if err := st.SaveNode(&NodeRecord{ID: "n-hot", Secret: "sec-hot", Status: graph.StatusOffline, Meta: NodeMeta{Alias: "a0"}}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	if err := st.SaveNode(&NodeRecord{ID: "n-gone", Secret: "sec-gone", Status: graph.StatusOffline}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	spawn := func(fn func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				fn(i)
			}
		}()
	}
	spawn(func(i int) {
		mustHeartbeat(t, st, "n-hot", time.Now().Add(-time.Hour).Unix()+int64(i)*60)
	})
	spawn(func(i int) {
		if _, err := st.UpdateNodeMeta("n-hot", NodeMeta{Alias: fmt.Sprintf("a-%d", i), Tags: []string{fmt.Sprintf("t%d", i)}}); err != nil {
			t.Errorf("UpdateNodeMeta: %v", err)
		}
	})
	spawn(func(i int) {
		if err := st.UpdateHost("n-hot", protocol.HostSummary{Hostname: fmt.Sprintf("h-%d", i)}); err != nil {
			t.Errorf("UpdateHost: %v", err)
		}
		if err := st.SaveTopologyReport("n-hot", protocol.NodeTopologyReport{
			CollectedAt: int64(i),
			Sensors:     []protocol.SensorReading{{Name: "core", Kind: "temp", Value: 50 + float64(i%10)}},
		}); err != nil {
			t.Errorf("SaveTopologyReport: %v", err)
		}
		if err := st.SaveNodeLayout("n-hot", map[string]NodeLayoutOverride{"cpu": {X: float64(i)}}); err != nil {
			t.Errorf("SaveNodeLayout: %v", err)
		}
	})

	time.Sleep(30 * time.Millisecond)
	if err := st.DeleteNode("n-gone"); err != nil {
		t.Fatalf("DeleteNode: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	close(stop)
	wg.Wait()

	before, ok := st.GetNode("n-hot")
	if !ok {
		t.Fatal("n-hot missing before Close")
	}
	if _, ok := st.GetNode("n-gone"); ok {
		t.Fatal("n-gone resurrected in memory after delete")
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reloaded := newStubSQLStore(t, db, RetentionConfig{MetricsHours: 168})
	after, ok := reloaded.GetNode("n-hot")
	if !ok {
		t.Fatal("n-hot missing after reload")
	}
	if after.LastSeen.Unix() != before.LastSeen.Unix() ||
		after.Status != before.Status ||
		after.Meta.Alias != before.Meta.Alias ||
		after.Host.Hostname != before.Host.Hostname ||
		after.AgentVersion != before.AgentVersion {
		t.Fatalf("reloaded state mismatch:\nbefore: %+v\nafter:  %+v", before, after)
	}
	if len(after.Meta.Tags) == 0 {
		t.Fatalf("meta tags lost: %+v", after.Meta)
	}
	if _, ok := reloaded.GetNode("n-gone"); ok {
		t.Fatal("deleted node resurrected after reload")
	}
	if topo, ok := reloaded.GetTopologyReport("n-hot"); !ok || topo.NodeID != "n-hot" {
		t.Fatalf("topology lost after reload: %+v", topo)
	}
}

func TestSQLCloseWaitsForOutstandingFlushes(t *testing.T) {
	db := newStubDB()
	st := newStubSQLStore(t, db, RetentionConfig{MetricsHours: 24})
	if err := st.SaveNode(&NodeRecord{ID: "n-flush", Secret: "s", Status: graph.StatusOnline}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	// First heartbeat kicks off the async metrics flush goroutine; Close must
	// wait for it instead of racing the DB shutdown.
	mustHeartbeat(t, st, "n-flush", time.Now().Unix())
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reloaded := newStubSQLStore(t, db, RetentionConfig{MetricsHours: 24})
	if _, ok := reloaded.GetNode("n-flush"); !ok {
		t.Fatal("node row lost after Close raced async flush")
	}
}

// ---------------------------------------------------------------------------
// P1-10: token consumption and node cascades surface SQL failures; restart
// never restores a consumed token or a deleted node.
// ---------------------------------------------------------------------------

func TestSQLP110TokenConsumptionDurable(t *testing.T) {
	db := newStubDB()
	st := newStubSQLStore(t, db, RetentionConfig{})
	tok, err := st.CreateToken(false, time.Hour)
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}

	db.setFailExec("tokens", errors.New("injected tokens delete failure"))
	if ok, err := st.ValidateAndConsumeToken(tok); ok || err == nil {
		t.Fatalf("expected durable delete failure, ok=%v err=%v", ok, err)
	}
	if _, exists := st.mem.state.Tokens[tok]; !exists {
		t.Fatal("memory token vanished despite failed durable delete")
	}
	db.clearFailExec("tokens")

	if ok, err := st.ValidateAndConsumeToken(tok); !ok || err != nil {
		t.Fatalf("retry consumption: ok=%v err=%v", ok, err)
	}

	reloaded := newStubSQLStore(t, db, RetentionConfig{})
	if ok, err := reloaded.ValidateAndConsumeToken(tok); ok || err != nil {
		t.Fatalf("consumed token resurrected after restart: ok=%v err=%v", ok, err)
	}

	rtok, err := st.CreateToken(true, 0)
	if err != nil {
		t.Fatalf("CreateToken reusable: %v", err)
	}
	if ok, err := st.ValidateAndConsumeToken(rtok); !ok || err != nil {
		t.Fatalf("reusable validation: ok=%v err=%v", ok, err)
	}
	reloaded2 := newStubSQLStore(t, db, RetentionConfig{})
	if ok, err := reloaded2.ValidateAndConsumeToken(rtok); !ok || err != nil {
		t.Fatalf("reusable token lost after restart: ok=%v err=%v", ok, err)
	}
}

func TestSQLP110DeleteNodeCascadeFailures(t *testing.T) {
	db := newStubDB()
	st := newStubSQLStore(t, db, RetentionConfig{MetricsHours: 24})
	if err := st.SaveNode(&NodeRecord{ID: "n-del", Secret: "sec", Status: graph.StatusOffline}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	mustHeartbeat(t, st, "n-del", time.Now().Unix())
	if _, err := st.MergeNodeKernelLogs("n-del", []protocol.DmesgEntry{{Level: "info", Time: "t1", Message: "m"}}); err != nil {
		t.Fatalf("MergeNodeKernelLogs: %v", err)
	}
	if _, err := st.UpsertManualAIEndpoint(protocol.ManualAIEndpoint{ID: "ep1", NodeID: "n-del", Name: "x", Engine: "vllm", URL: "http://x"}); err != nil {
		t.Fatalf("UpsertManualAIEndpoint: %v", err)
	}
	if err := st.SaveTopologyReport("n-del", protocol.NodeTopologyReport{
		CollectedAt: time.Now().Unix(),
		Sensors:     []protocol.SensorReading{{Name: "core", Kind: "temp", Value: 50}},
	}); err != nil {
		t.Fatalf("SaveTopologyReport: %v", err)
	}
	// Drain the async sensor flush spawned above so it cannot race DeleteNode,
	// then mark offline so the cascade delete is not rejected as online.
	st.flushWg.Wait()
	if err := st.SetNodeStatus("n-del", graph.StatusOffline); err != nil {
		t.Fatalf("SetNodeStatus: %v", err)
	}

	for _, tbl := range []string{"nodes", "metrics_samples", "sensor_samples", "kernel_logs", "ai_endpoints"} {
		db.setFailExec(tbl, fmt.Errorf("injected failure on %s", tbl))
		if err := st.DeleteNode("n-del"); err == nil {
			t.Fatalf("DeleteNode with failing %s: expected error", tbl)
		}
		db.clearFailExec(tbl)
		if _, ok := st.GetNode("n-del"); !ok {
			t.Fatalf("node vanished from memory after failed delete (%s)", tbl)
		}
	}

	if err := st.DeleteNode("n-del"); err != nil {
		t.Fatalf("final DeleteNode: %v", err)
	}
	if _, ok := st.GetNode("n-del"); ok {
		t.Fatal("node still in memory after successful delete")
	}
	reloaded := newStubSQLStore(t, db, RetentionConfig{MetricsHours: 24})
	if _, ok := reloaded.GetNode("n-del"); ok {
		t.Fatal("deleted node resurrected after restart")
	}
	if eps := reloaded.ListManualAIEndpoints(""); len(eps) != 0 {
		t.Fatalf("AI endpoints survived node delete: %+v", eps)
	}
}

// ---------------------------------------------------------------------------
// P1-11: failed hydration (query errors, invalid rows, mid-iteration failures)
// leaves all original database records untouched and blocks store init.
// ---------------------------------------------------------------------------

func TestSQLP111HydrationFailuresPreserveTables(t *testing.T) {
	db := newStubDB()
	repo := newStubSQLRepo(db)
	handle := repo.db
	ctx := context.Background()
	ctxInit, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := repo.ensureSchema(ctxInit); err != nil {
		t.Fatalf("ensureSchema: %v", err)
	}

	rules := []AlertRule{{ID: "r1", Name: "CPU", Enabled: true, Type: "cpu", Severity: "warn", Threshold: 90}}
	if err := repo.replaceAlertRules(ctx, repo.db, rules); err != nil {
		t.Fatalf("replaceAlertRules: %v", err)
	}
	events := []AlertEvent{{ID: "e1", RuleID: "r1", NodeID: "n1", TriggeredAtUnix: 100}}
	if err := repo.replaceAlertEvents(ctx, repo.db, events); err != nil {
		t.Fatalf("replaceAlertEvents: %v", err)
	}
	hooks := []WebhookTarget{{ID: "w1", Name: "hook", Kind: WebhookKindSlack, URL: "http://hook"}}
	if err := repo.replaceAlertWebhooks(ctx, repo.db, hooks); err != nil {
		t.Fatalf("replaceAlertWebhooks: %v", err)
	}
	audits := []AuditEvent{{ID: "a1", TimestampUnix: 5, Summary: "s"}}
	if err := repo.replaceAuditEvents(ctx, repo.db, audits); err != nil {
		t.Fatalf("replaceAuditEvents: %v", err)
	}
	ws := map[string][]protocol.WebSvcTargetConfig{"n1": {{ID: "t1", Name: "svc"}}}
	if err := repo.replaceWebserviceTargets(ctx, repo.db, ws); err != nil {
		t.Fatalf("replaceWebserviceTargets: %v", err)
	}

	// Failing alert_rules query must abort, not seed defaults over the table.
	db.setFailQuery("alert_rules", errors.New("injected rules query failure"))
	if _, err := newSQLAlertStore(repo); err == nil {
		t.Fatal("expected alert_rules query error")
	}
	db.clearFailQuery("alert_rules")

	// Invalid row JSON must abort with the table untouched.
	if _, err := handle.ExecContext(ctx, `INSERT INTO "alert_rules" (id, rule_json) VALUES (?, ?)`, "bad", "not-json"); err != nil {
		t.Fatalf("insert bad rule row: %v", err)
	}
	if _, err := newSQLAlertStore(repo); err == nil {
		t.Fatal("expected alert_rules decode error")
	}
	if got := len(db.tables["alert_rules"].rows); got != 2 {
		t.Fatalf("alert_rules rows changed by failed hydration: %d", got)
	}

	// Failing events query.
	db.setFailQuery("alert_events", errors.New("injected events failure"))
	if _, err := newSQLAlertStore(repo); err == nil {
		t.Fatal("expected alert_events query error")
	}
	db.clearFailQuery("alert_events")

	// Failing webhooks query.
	db.setFailQuery("alert_webhooks", errors.New("injected webhooks failure"))
	if _, err := newSQLAlertStore(repo); err == nil {
		t.Fatal("expected alert_webhooks query error")
	}
	db.clearFailQuery("alert_webhooks")

	// Failing audit query.
	db.setFailQuery("audit_events", errors.New("injected audit failure"))
	if _, err := newSQLAuditStore(repo); err == nil {
		t.Fatal("expected audit_events query error")
	}
	db.clearFailQuery("audit_events")

	// Failing webservices query.
	db.setFailQuery("webservices_targets", errors.New("injected webservices failure"))
	if _, err := newSQLWebservicesStore(repo); err == nil {
		t.Fatal("expected webservices_targets query error")
	}
	db.clearFailQuery("webservices_targets")

	// Nodes hydration failure blocks NewSQLStore entirely.
	for i := 0; i < 3; i++ {
		rec := NodeRecord{ID: fmt.Sprintf("n-h%d", i), Secret: "s", Status: graph.StatusOffline}
		if err := repo.upsertNodeState(ctx, repo.db, &rec, nil, nil); err != nil {
			t.Fatalf("upsertNodeState: %v", err)
		}
	}
	db.setFailQuery("nodes", errors.New("injected nodes failure"))
	if _, err := NewSQLStore(repo, RetentionConfig{}, log.New(io.Discard, "", 0)); err == nil {
		t.Fatal("expected nodes hydration error")
	}
	db.clearFailQuery("nodes")

	// Mid-iteration failure on nodes must abort hydration with rows intact.
	db.setIterErr("nodes", errors.New("injected mid-iteration failure"))
	if _, err := NewSQLStore(repo, RetentionConfig{}, log.New(io.Discard, "", 0)); err == nil {
		t.Fatal("expected nodes iteration error")
	}
	if got := len(db.tables["nodes"].rows); got != 3 {
		t.Fatalf("nodes rows changed by failed hydration: %d", got)
	}
	db.clearIterErr("nodes")

	// Reset the rules table to a clean single rule so the final load decodes.
	if err := repo.replaceAlertRules(ctx, repo.db, rules); err != nil {
		t.Fatalf("reset rules: %v", err)
	}

	// Sanity: everything loads cleanly now.
	st, err := NewSQLStore(repo, RetentionConfig{}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("final NewSQLStore: %v", err)
	}
	if n := len(st.ListNodes()); n != 3 {
		t.Fatalf("expected 3 hydrated nodes, got %d", n)
	}
	alertSt, err := newSQLAlertStore(repo)
	if err != nil {
		t.Fatalf("final newSQLAlertStore: %v", err)
	}
	// S1：SQL 初始化经 mergeMissingBuiltinAlertRules 补齐缺失内置规则——
	// 用户规则 r1 保留 + 13 条内置默认（r1 非内置 ID，全部补入）。
	if len(alertSt.ListRules()) != 14 {
		t.Fatalf("expected 14 rules (r1 + 13 builtin), got %d", len(alertSt.ListRules()))
	}
}

// ---------------------------------------------------------------------------
// P1-12: round-trip migration preserves 7-day metrics, sensor history,
// credentials, and active tokens while excluding deleted nodes and consumed
// tokens; the reverse migration stages an authoritative destination.
// ---------------------------------------------------------------------------

func TestSQLP112MigrationRoundTrip(t *testing.T) {
	dir := t.TempDir()
	local, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := local.SaveNode(&NodeRecord{ID: "n-old", Secret: "sec-old", Status: graph.StatusOffline, Meta: NodeMeta{Alias: "old"}}); err != nil {
		t.Fatalf("SaveNode n-old: %v", err)
	}
	if err := local.SaveNode(&NodeRecord{ID: "n-keep", Secret: "sec-keep", Status: graph.StatusOffline}); err != nil {
		t.Fatalf("SaveNode n-keep: %v", err)
	}
	// 7 days of 15-minute metrics on n-keep. UpdateHeartbeat clamps
	// timestamps to now±300s, so seed the per-node maps directly.
	base := time.Now().Add(-7 * 24 * time.Hour).Unix()
	nowTS := time.Now().Unix()
	local.mu.Lock()
	for i := 0; i < 7*24*4; i++ {
		local.metricArchive["n-keep"] = append(local.metricArchive["n-keep"], HostMetricSample{
			TS: base + int64(i)*900, CPUPct: float64(i % 50), MemUsedBytes: 1 << 30, MemTotalBytes: 8 << 30,
		})
	}
	for i := 0; i < 180; i++ {
		local.metricHistory["n-keep"] = append(local.metricHistory["n-keep"], HostMetricSample{
			TS: nowTS - int64(179-i)*300, CPUPct: float64(i % 50), MemUsedBytes: 1 << 30, MemTotalBytes: 8 << 30,
		})
	}
	local.mu.Unlock()
	if err := local.SaveTopologyReport("n-keep", protocol.NodeTopologyReport{
		CollectedAt: nowTS,
		Sensors:     []protocol.SensorReading{{Name: "core", Kind: "temp", Value: 55}},
	}); err != nil {
		t.Fatalf("SaveTopologyReport: %v", err)
	}
	if _, err := local.MergeNodeKernelLogs("n-keep", []protocol.DmesgEntry{{Level: "info", Time: "t1", Message: "boot"}}); err != nil {
		t.Fatalf("MergeNodeKernelLogs: %v", err)
	}
	reusableTok, err := local.CreateToken(true, 0)
	if err != nil {
		t.Fatalf("CreateToken reusable: %v", err)
	}
	oneTimeTok, err := local.CreateToken(false, time.Hour)
	if err != nil {
		t.Fatalf("CreateToken one-time: %v", err)
	}
	if ok, err := local.ValidateAndConsumeToken(oneTimeTok); !ok || err != nil {
		t.Fatalf("consume one-time token: ok=%v err=%v", ok, err)
	}
	if err := local.DeleteNode("n-old"); err != nil {
		t.Fatalf("DeleteNode n-old: %v", err)
	}
	if err := local.Close(); err != nil {
		t.Fatalf("Close local: %v", err)
	}

	// Point MigrateToSQLDatabase at the stub engine.
	db := newStubDB()
	oldOpen := openSQLDB
	openSQLDB = func(cfg DatabaseSettingsConfig) (*sqlRepo, error) {
		return newStubSQLRepo(db), nil
	}
	defer func() { openSQLDB = oldOpen }()

	srv := NewServer(Config{DataDir: dir}, local, nil, log.New(io.Discard, "", 0))
	summary, err := srv.MigrateToSQLDatabase(context.Background(), DatabaseSettingsConfig{Driver: "postgres", Host: "h", Port: 5432, Database: "d"})
	if err != nil {
		t.Fatalf("MigrateToSQLDatabase: %v", err)
	}
	if summary.Nodes != 1 {
		t.Fatalf("expected 1 migrated node (n-old deleted), got %d", summary.Nodes)
	}
	if summary.Tokens != 1 {
		t.Fatalf("expected 1 migrated token (one-time consumed), got %d", summary.Tokens)
	}

	reloaded := newStubSQLStore(t, db, RetentionConfig{MetricsHours: 168})
	rec, ok := reloaded.GetNode("n-keep")
	if !ok {
		t.Fatal("n-keep missing after migration+reload")
	}
	if rec.Secret != "sec-keep" {
		t.Fatalf("credential lost: secret=%q", rec.Secret)
	}
	if _, ok := reloaded.GetNode("n-old"); ok {
		t.Fatal("deleted node migrated")
	}
	var oldSamples int
	for _, m := range reloaded.GetNodeMetricsHistory("n-keep", 0) {
		if m.TS < time.Now().Unix()-24*3600 {
			oldSamples++
		}
	}
	if oldSamples < 500 {
		t.Fatalf("7-day metrics not preserved: only %d samples older than 24h", oldSamples)
	}
	if snaps := reloaded.GetSensorHistory24h("n-keep"); len(snaps) == 0 {
		t.Fatal("sensor history lost")
	}
	if ok, err := reloaded.ValidateAndConsumeToken(reusableTok); !ok || err != nil {
		t.Fatalf("active token lost: ok=%v err=%v", ok, err)
	}
	if ok, err := reloaded.ValidateAndConsumeToken(oneTimeTok); ok || err != nil {
		t.Fatalf("consumed token resurrected: ok=%v err=%v", ok, err)
	}

	// Reverse migration into a directory holding obsolete local state.
	dir2 := t.TempDir()
	stale, err := NewFileStore(dir2)
	if err != nil {
		t.Fatalf("NewFileStore dir2: %v", err)
	}
	if err := stale.SaveNode(&NodeRecord{ID: "n-stale", Secret: "sec-stale", Status: graph.StatusOffline}); err != nil {
		t.Fatalf("SaveNode stale: %v", err)
	}
	staleTok, err := stale.CreateToken(true, 0)
	if err != nil {
		t.Fatalf("CreateToken stale: %v", err)
	}
	if _, err := stale.MergeNodeKernelLogs("n-stale", []protocol.DmesgEntry{{Level: "info", Time: "t0", Message: "old"}}); err != nil {
		t.Fatalf("MergeNodeKernelLogs stale: %v", err)
	}
	if err := stale.Close(); err != nil {
		t.Fatalf("Close stale: %v", err)
	}

	srv2 := NewServer(Config{DataDir: dir2}, reloaded, nil, log.New(io.Discard, "", 0))
	rev, err := srv2.MigrateActiveStoresToLocal(context.Background(), dir2)
	if err != nil {
		t.Fatalf("MigrateActiveStoresToLocal: %v", err)
	}
	if rev.Nodes != 1 {
		t.Fatalf("expected 1 exported node, got %d", rev.Nodes)
	}
	if rev.Tokens != 1 {
		t.Fatalf("expected 1 exported token, got %d", rev.Tokens)
	}

	rawState, err := os.ReadFile(filepath.Join(dir2, "state.json"))
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	for _, want := range []string{"n-keep", reusableTok} {
		if !strings.Contains(string(rawState), want) {
			t.Fatalf("state.json missing %q: %s", want, rawState)
		}
	}
	for _, unwanted := range []string{"n-stale", staleTok, oneTimeTok} {
		if strings.Contains(string(rawState), unwanted) {
			t.Fatalf("state.json still contains obsolete %q", unwanted)
		}
	}

	var metrics map[string][]HostMetricSample
	rawMetrics, err := os.ReadFile(filepath.Join(dir2, "metrics_history.json"))
	if err != nil {
		t.Fatalf("read metrics_history.json: %v", err)
	}
	if err := json.Unmarshal(rawMetrics, &metrics); err != nil {
		t.Fatalf("decode metrics_history.json: %v", err)
	}
	if len(metrics["n-keep"]) < 500 {
		t.Fatalf("expected >=500 metric samples for n-keep, got %d", len(metrics["n-keep"]))
	}
	var oldest, newest int64 = 1 << 62, 0
	for _, m := range metrics["n-keep"] {
		if m.TS < oldest {
			oldest = m.TS
		}
		if m.TS > newest {
			newest = m.TS
		}
	}
	if newest-oldest < 6*24*3600 {
		t.Fatalf("metric span only %ds, expected >= 6 days", newest-oldest)
	}

	rawSensor, err := os.ReadFile(filepath.Join(dir2, "sensor_history.json"))
	if err != nil {
		t.Fatalf("read sensor_history.json: %v", err)
	}
	if !strings.Contains(string(rawSensor), "n-keep") {
		t.Fatal("sensor_history.json missing n-keep")
	}

	klog, err := os.ReadFile(filepath.Join(dir2, "kernel_logs", "n-keep.json"))
	if err != nil {
		t.Fatalf("read n-keep kernel log: %v", err)
	}
	if !strings.Contains(string(klog), "boot") {
		t.Fatalf("n-keep kernel log missing content: %s", klog)
	}
	if _, err := os.Stat(filepath.Join(dir2, "kernel_logs", "n-stale.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("stale kernel log file survived authoritative migration")
	}

	// The exported local files must reload as the authoritative state.
	final, err := NewFileStore(dir2)
	if err != nil {
		t.Fatalf("reload dir2: %v", err)
	}
	if _, ok := final.GetNode("n-keep"); !ok {
		t.Fatal("n-keep missing from final local state")
	}
	if _, ok := final.GetNode("n-stale"); ok {
		t.Fatal("n-stale survived in final local state")
	}
	if len(final.GetNodeMetricsHistory("n-keep", 0)) < 500 {
		t.Fatal("final local metric history truncated")
	}
}

// ---------------------------------------------------------------------------
// P1-13: A mid-migration SQL failure (node, token, metrics, sensor, and
// kernel-log phases) rolls back the single migration transaction; the
// pre-existing destination DB rows remain 100% intact after rollback.
// ---------------------------------------------------------------------------

func TestSQLMigrateMidFailRollbackIntact(t *testing.T) {
	// Local authoritative source: two nodes, two tokens, two metrics rows, two
	// sensor rows, and one kernel-log row.
	dir := t.TempDir()
	local, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := local.SaveNode(&NodeRecord{ID: "n1", Secret: "s1", Status: graph.StatusOffline}); err != nil {
		t.Fatalf("SaveNode n1: %v", err)
	}
	if err := local.SaveNode(&NodeRecord{ID: "n2", Secret: "s2", Status: graph.StatusOffline}); err != nil {
		t.Fatalf("SaveNode n2: %v", err)
	}
	nowTS := time.Now().Unix()
	local.mu.Lock()
	local.metricHistory["n1"] = append(local.metricHistory["n1"], HostMetricSample{TS: nowTS - 3600, CPUPct: 10, MemUsedBytes: 1 << 30, MemTotalBytes: 8 << 30})
	local.metricHistory["n2"] = append(local.metricHistory["n2"], HostMetricSample{TS: nowTS - 1800, CPUPct: 20, MemUsedBytes: 1 << 30, MemTotalBytes: 8 << 30})
	local.sensorHistory["n1"] = append(local.sensorHistory["n1"], SensorSnapshot{TimestampUnix: nowTS - 3600, Temps: []SensorPoint{{Name: "core", Value: 55}}})
	local.sensorHistory["n2"] = append(local.sensorHistory["n2"], SensorSnapshot{TimestampUnix: nowTS - 1800, Temps: []SensorPoint{{Name: "core", Value: 45}}})
	local.mu.Unlock()
	if _, err := local.MergeNodeKernelLogs("n1", []protocol.DmesgEntry{{Level: "info", Time: "t1", Message: "boot"}}); err != nil {
		t.Fatalf("MergeNodeKernelLogs n1: %v", err)
	}
	tok1, err := local.CreateToken(true, 0)
	if err != nil {
		t.Fatalf("CreateToken tok1: %v", err)
	}
	tok2, err := local.CreateToken(true, 0)
	if err != nil {
		t.Fatalf("CreateToken tok2: %v", err)
	}
	if err := local.Close(); err != nil {
		t.Fatalf("Close local: %v", err)
	}

	db := newStubDB()
	// Seed the destination with the same local data plus an extra pre-existing
	// node "n0", token "tok0", and metric/sensor/kernel-log rows; all of these
	// must remain intact after the rollback phases below.
	destRepo := newStubSQLRepo(db)
	if err := destRepo.ensureSchema(context.Background()); err != nil {
		t.Fatalf("ensureSchema: %v", err)
	}
	destRecs := []NodeRecord{
		{ID: "n0", Secret: "s0", Status: graph.StatusOnline},
		{ID: "n1", Secret: "s1", Status: graph.StatusOffline},
		{ID: "n2", Secret: "s2", Status: graph.StatusOffline},
	}
	for _, rec := range destRecs {
		if err := destRepo.upsertNodeState(context.Background(), destRepo.db, &rec, nil, nil); err != nil {
			t.Fatalf("upsertNodeState %s: %v", rec.ID, err)
		}
	}
	if err := destRepo.upsertMetricsSamples(context.Background(), destRepo.db, "n0", "recent", []HostMetricSample{{TS: nowTS - 7200, CPUPct: 5, MemUsedBytes: 1 << 30, MemTotalBytes: 8 << 30}}); err != nil {
		t.Fatalf("upsertMetricsSamples n0: %v", err)
	}
	if err := destRepo.upsertSensorSamples(context.Background(), destRepo.db, "n0", "recent", []SensorSnapshot{{TimestampUnix: nowTS - 7200}}); err != nil {
		t.Fatalf("upsertSensorSamples n0: %v", err)
	}
	if err := destRepo.appendKernelLogs(context.Background(), destRepo.db, "n0", []protocol.DmesgEntry{{Level: "info", Time: "t0", Message: "old"}}, 1000); err != nil {
		t.Fatalf("appendKernelLogs n0: %v", err)
	}
	if err := destRepo.upsertToken(context.Background(), destRepo.db, &TokenRecord{Token: "tok0", Reusable: true, CreatedAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatalf("upsertToken tok0: %v", err)
	}

	oldOpen := openSQLDB
	openSQLDB = func(cfg DatabaseSettingsConfig) (*sqlRepo, error) {
		return newStubSQLRepo(db), nil
	}
	defer func() { openSQLDB = oldOpen }()

	srv := NewServer(Config{DataDir: dir}, local, nil, log.New(io.Discard, "", 0))

	// Run the migration several times with a different failure key injected
	// each time, so the migration hits a different phase on each run.
	for i, failTable := range []string{"nodes", "tokens", "metrics_samples", "sensor_samples", "kernel_logs"} {
		db.setFailExec(failTable, errors.New("injected failure on "+failTable))
		if _, err := srv.MigrateToSQLDatabase(context.Background(), DatabaseSettingsConfig{Driver: "postgres"}); err == nil {
			t.Fatalf("run %d: expected failure on %s", i, failTable)
		}
		db.clearFailExec(failTable)
	}

	// The migration hit a different phase on each run and the single
	// transaction rolled back completely each time, so the destination is
	// exactly as the seed left it: nodes n0/n1/n2, token tok0, and
	// metric/sensor/kernel-log rows for n0.
	reloaded := newStubSQLStore(t, db, RetentionConfig{MetricsHours: 168})
	if _, ok := reloaded.GetNode("n0"); !ok {
		t.Fatal("SQL node n0 missing after rollback")
	}
	if _, ok := reloaded.GetNode("n1"); !ok {
		t.Fatal("SQL node n1 missing after rollback")
	}
	if _, ok := reloaded.GetNode("n2"); !ok {
		t.Fatal("SQL node n2 missing after rollback")
	}
	if ok, err := reloaded.ValidateAndConsumeToken("tok0"); !ok || err != nil {
		t.Fatalf("SQL token tok0 missing after rollback: ok=%v err=%v", ok, err)
	}
	if ok, err := reloaded.ValidateAndConsumeToken(tok1); ok || err != nil {
		t.Fatalf("SQL token tok1 survived rollback: ok=%v err=%v", ok, err)
	}
	if ok, err := reloaded.ValidateAndConsumeToken(tok2); ok || err != nil {
		t.Fatalf("SQL token tok2 survived rollback: ok=%v err=%v", ok, err)
	}
	if got := len(db.tables["metrics_samples"].rows); got != 1 {
		t.Fatalf("metrics_samples rows changed by failed migration: %d", got)
	}
	if got := len(db.tables["kernel_logs"].rows); got != 1 {
		t.Fatalf("kernel_logs rows changed by failed migration: %d", got)
	}
}

// ---------------------------------------------------------------------------
// P1-04: schema DDL must stay within the PostgreSQL/MySQL type intersection
// (SMALLINT for the reusable flag, never TINYINT which PostgreSQL lacks) and
// create every table for both drivers.
// ---------------------------------------------------------------------------

func TestSQLP104SchemaDDLDriverCompat(t *testing.T) {
	for _, driver := range []string{"postgres", "mysql"} {
		db := newStubDB()
		repo := &sqlRepo{db: sql.OpenDB(db.connector()), driver: driver}
		ctx := context.Background()
		if err := repo.ensureSchema(ctx); err != nil {
			t.Fatalf("ensureSchema(%s): %v", driver, err)
		}
		joined := strings.Join(repo.schemaDDLs(), "\n")
		upper := strings.ToUpper(joined)
		if strings.Contains(upper, "TINYINT") {
			t.Fatalf("schema for %s uses TINYINT (unsupported by PostgreSQL)", driver)
		}
		if !strings.Contains(upper, "SMALLINT") {
			t.Fatalf("schema for %s missing SMALLINT", driver)
		}
		if !strings.Contains(joined, "reusable SMALLINT") {
			t.Fatalf("tokens.reusable is not SMALLINT for %s:\n%s", driver, joined)
		}
		for _, tbl := range []string{"nodes", "tokens", "ai_endpoints", "metrics_samples", "sensor_samples", "kernel_logs", "alert_rules", "alert_events", "alert_webhooks", "audit_events", "webservices_targets"} {
			if _, ok := db.tables[tbl]; !ok {
				t.Fatalf("table %s missing for driver %s", tbl, driver)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// P1-05: DeleteNode serializes with in-flight async flushes via a per-node
// lifecycle lock plus a deletion tombstone, so late flushes are rejected and
// cannot resurrect a deleted node or its rows.
// ---------------------------------------------------------------------------

func TestSQLP105DeleteNodeRejectsLateSensorFlush(t *testing.T) {
	db := newStubDB()
	st := newStubSQLStore(t, db, RetentionConfig{MetricsHours: 24, SensorHours: 24})
	if err := st.SaveNode(&NodeRecord{ID: "n-r", Secret: "sec", Status: graph.StatusOffline}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	st.mem.mu.Lock()
	st.mem.sensorHistory["n-r"] = []SensorSnapshot{{TimestampUnix: time.Now().Unix(), Temps: []SensorPoint{{Name: "core", Value: 50}}}}
	st.mem.mu.Unlock()

	entered := make(chan struct{})
	release := make(chan struct{})
	oldGate := sqlTestFlushGate
	sqlTestFlushGate = func(nodeID string) {
		if nodeID != "n-r" {
			return
		}
		close(entered)
		<-release
	}
	defer func() { sqlTestFlushGate = oldGate }()

	flushDone := make(chan struct{})
	go func() {
		defer close(flushDone)
		st.flushNodeSensorsToSQL("n-r")
	}()
	<-entered

	if err := st.DeleteNode("n-r"); err != nil {
		t.Fatalf("DeleteNode: %v", err)
	}
	close(release)
	<-flushDone

	if _, ok := st.GetNode("n-r"); ok {
		t.Fatal("node resurrected in memory after late sensor flush")
	}
	reloaded := newStubSQLStore(t, db, RetentionConfig{MetricsHours: 24})
	if _, ok := reloaded.GetNode("n-r"); ok {
		t.Fatal("deleted node resurrected in SQL after late sensor flush")
	}
	if rows := db.tables["sensor_samples"].rows; len(rows) != 0 {
		t.Fatalf("late sensor flush wrote %d rows", len(rows))
	}
}

func TestSQLP105DeleteNodeRejectsLateMetricsFlush(t *testing.T) {
	db := newStubDB()
	st := newStubSQLStore(t, db, RetentionConfig{MetricsHours: 24})
	if err := st.SaveNode(&NodeRecord{ID: "n-m", Secret: "sec", Status: graph.StatusOffline}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	st.mem.mu.Lock()
	st.mem.metricHistory["n-m"] = []HostMetricSample{{TS: time.Now().Unix(), CPUPct: 10, MemUsedBytes: 1 << 30, MemTotalBytes: 8 << 30}}
	st.mem.mu.Unlock()

	entered := make(chan struct{})
	release := make(chan struct{})
	oldGate := sqlTestFlushGate
	sqlTestFlushGate = func(nodeID string) {
		if nodeID != "n-m" {
			return
		}
		close(entered)
		<-release
	}
	defer func() { sqlTestFlushGate = oldGate }()

	flushDone := make(chan struct{})
	go func() {
		defer close(flushDone)
		st.flushNodeMetricsToSQL("n-m")
	}()
	<-entered

	if err := st.DeleteNode("n-m"); err != nil {
		t.Fatalf("DeleteNode: %v", err)
	}
	close(release)
	<-flushDone

	if _, ok := st.GetNode("n-m"); ok {
		t.Fatal("node resurrected in memory after late metrics flush")
	}
	reloaded := newStubSQLStore(t, db, RetentionConfig{MetricsHours: 24})
	if _, ok := reloaded.GetNode("n-m"); ok {
		t.Fatal("deleted node resurrected in SQL after late metrics flush")
	}
	if rows := db.tables["metrics_samples"].rows; len(rows) != 0 {
		t.Fatalf("late metrics flush wrote %d rows", len(rows))
	}
}

func TestSQLP105DeleteNodeRejectsLateKernelLogFlush(t *testing.T) {
	db := newStubDB()
	st := newStubSQLStore(t, db, RetentionConfig{MetricsHours: 24, KernelLines: 1000})
	if err := st.SaveNode(&NodeRecord{ID: "n-k", Secret: "sec", Status: graph.StatusOffline}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	oldGate := sqlTestFlushGate
	sqlTestFlushGate = func(nodeID string) {
		if nodeID != "n-k" {
			return
		}
		close(entered)
		<-release
	}
	defer func() { sqlTestFlushGate = oldGate }()

	if _, err := st.MergeNodeKernelLogs("n-k", []protocol.DmesgEntry{{Level: "info", Time: "t1", Message: "m"}}); err != nil {
		t.Fatalf("MergeNodeKernelLogs: %v", err)
	}
	<-entered

	if err := st.DeleteNode("n-k"); err != nil {
		t.Fatalf("DeleteNode: %v", err)
	}
	close(release)
	st.flushWg.Wait()

	if _, ok := st.GetNode("n-k"); ok {
		t.Fatal("node resurrected in memory after late kernel log flush")
	}
	reloaded := newStubSQLStore(t, db, RetentionConfig{MetricsHours: 24})
	if _, ok := reloaded.GetNode("n-k"); ok {
		t.Fatal("deleted node resurrected in SQL after late kernel log flush")
	}
	if rows := db.tables["kernel_logs"].rows; len(rows) != 0 {
		t.Fatalf("late kernel log flush wrote %d rows", len(rows))
	}
}

// ---------------------------------------------------------------------------
// P1-06: migrating into a non-empty SQL DB prunes stale rows (deleted nodes,
// consumed tokens, orphaned samples) so a SQL -> Local -> SQL round trip never
// resurrects them.
// ---------------------------------------------------------------------------

func TestSQLP106MigrationPrunesStaleSQLState(t *testing.T) {
	db := newStubDB()
	repo := newStubSQLRepo(db)
	ctx := context.Background()
	if err := repo.ensureSchema(ctx); err != nil {
		t.Fatalf("ensureSchema: %v", err)
	}
	// Seed stale SQL state from an earlier lifetime.
	staleRec := NodeRecord{ID: "n-stale", Secret: "sec-stale", Status: graph.StatusOffline}
	if err := repo.upsertNodeState(ctx, repo.db, &staleRec, nil, nil); err != nil {
		t.Fatalf("upsertNodeState stale: %v", err)
	}
	if err := repo.upsertToken(ctx, repo.db, &TokenRecord{Token: "tok-gone", Reusable: false, CreatedAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatalf("upsertToken consumed: %v", err)
	}
	if err := repo.upsertMetricsSamples(ctx, repo.db, "n-stale", "recent", []HostMetricSample{{TS: time.Now().Unix()}}); err != nil {
		t.Fatalf("upsertMetricsSamples: %v", err)
	}
	if err := repo.upsertSensorSamples(ctx, repo.db, "n-stale", "recent", []SensorSnapshot{{TimestampUnix: time.Now().Unix()}}); err != nil {
		t.Fatalf("upsertSensorSamples: %v", err)
	}
	if err := repo.appendKernelLogs(ctx, repo.db, "n-stale", []protocol.DmesgEntry{{Level: "info", Time: "t0", Message: "old"}}, 1000); err != nil {
		t.Fatalf("appendKernelLogs: %v", err)
	}
	if err := repo.upsertAIEndpoint(ctx, repo.db, protocol.ManualAIEndpoint{ID: "ep-stale", NodeID: "n-stale", Name: "x", Engine: "vllm", URL: "http://x"}); err != nil {
		t.Fatalf("upsertAIEndpoint: %v", err)
	}

	// Local authoritative source: only n-new plus one live token.
	dir := t.TempDir()
	local, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := local.SaveNode(&NodeRecord{ID: "n-new", Secret: "sec-new", Status: graph.StatusOffline}); err != nil {
		t.Fatalf("SaveNode n-new: %v", err)
	}
	liveTok, err := local.CreateToken(true, 0)
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}
	if err := local.Close(); err != nil {
		t.Fatalf("Close local: %v", err)
	}

	oldOpen := openSQLDB
	openSQLDB = func(cfg DatabaseSettingsConfig) (*sqlRepo, error) { return newStubSQLRepo(db), nil }
	defer func() { openSQLDB = oldOpen }()

	srv := NewServer(Config{DataDir: dir}, local, nil, log.New(io.Discard, "", 0))
	if _, err := srv.MigrateToSQLDatabase(ctx, DatabaseSettingsConfig{Driver: "postgres"}); err != nil {
		t.Fatalf("MigrateToSQLDatabase: %v", err)
	}

	reloaded := newStubSQLStore(t, db, RetentionConfig{MetricsHours: 168})
	if _, ok := reloaded.GetNode("n-stale"); ok {
		t.Fatal("stale SQL node survived migration")
	}
	if _, ok := reloaded.GetNode("n-new"); !ok {
		t.Fatal("n-new missing after migration")
	}
	if ok, _ := reloaded.ValidateAndConsumeToken("tok-gone"); ok {
		t.Fatal("consumed token resurrected after migration")
	}
	if ok, err := reloaded.ValidateAndConsumeToken(liveTok); !ok || err != nil {
		t.Fatalf("live token lost: ok=%v err=%v", ok, err)
	}
	if len(reloaded.GetNodeMetricsHistory("n-stale", 0)) != 0 {
		t.Fatal("stale metrics survived migration")
	}
	if eps := reloaded.ListManualAIEndpoints(""); len(eps) != 0 {
		t.Fatalf("stale AI endpoints survived: %+v", eps)
	}
}

func TestSQLP106SQLToSQLRoundTrip(t *testing.T) {
	db := newStubDB()
	repo := newStubSQLRepo(db)
	ctx := context.Background()
	if err := repo.ensureSchema(ctx); err != nil {
		t.Fatalf("ensureSchema: %v", err)
	}
	// Seed stale SQL state: a deleted node and a consumed one-time token.
	staleRec := NodeRecord{ID: "n-stale", Secret: "sec-stale", Status: graph.StatusOffline}
	if err := repo.upsertNodeState(ctx, repo.db, &staleRec, nil, nil); err != nil {
		t.Fatalf("upsertNodeState stale: %v", err)
	}
	if err := repo.upsertToken(ctx, repo.db, &TokenRecord{Token: "tok-gone", Reusable: false, CreatedAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatalf("upsertToken consumed: %v", err)
	}
	if err := repo.upsertMetricsSamples(ctx, repo.db, "n-stale", "recent", []HostMetricSample{{TS: time.Now().Unix()}}); err != nil {
		t.Fatalf("upsertMetricsSamples: %v", err)
	}
	if err := repo.appendKernelLogs(ctx, repo.db, "n-stale", []protocol.DmesgEntry{{Level: "info", Time: "t0", Message: "old"}}, 1000); err != nil {
		t.Fatalf("appendKernelLogs: %v", err)
	}

	// Local source with a fresh node.
	dir := t.TempDir()
	local, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := local.SaveNode(&NodeRecord{ID: "n-new", Secret: "sec-new", Status: graph.StatusOffline}); err != nil {
		t.Fatalf("SaveNode n-new: %v", err)
	}
	liveTok, err := local.CreateToken(true, 0)
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}
	if err := local.Close(); err != nil {
		t.Fatalf("Close local: %v", err)
	}

	oldOpen := openSQLDB
	openSQLDB = func(cfg DatabaseSettingsConfig) (*sqlRepo, error) { return newStubSQLRepo(db), nil }
	defer func() { openSQLDB = oldOpen }()

	srv := NewServer(Config{DataDir: dir}, local, nil, log.New(io.Discard, "", 0))
	if _, err := srv.MigrateToSQLDatabase(ctx, DatabaseSettingsConfig{Driver: "postgres"}); err != nil {
		t.Fatalf("MigrateToSQLDatabase: %v", err)
	}
	reloaded := newStubSQLStore(t, db, RetentionConfig{MetricsHours: 168})

	// SQL -> Local.
	dir2 := t.TempDir()
	srv2 := NewServer(Config{DataDir: dir2}, reloaded, nil, log.New(io.Discard, "", 0))
	if _, err := srv2.MigrateActiveStoresToLocal(context.Background(), dir2); err != nil {
		t.Fatalf("MigrateActiveStoresToLocal: %v", err)
	}

	// Local -> back into the same SQL DB.
	local2, err := NewFileStore(dir2)
	if err != nil {
		t.Fatalf("NewFileStore dir2: %v", err)
	}
	srv3 := NewServer(Config{DataDir: dir2}, local2, nil, log.New(io.Discard, "", 0))
	if _, err := srv3.MigrateToSQLDatabase(ctx, DatabaseSettingsConfig{Driver: "postgres"}); err != nil {
		t.Fatalf("second MigrateToSQLDatabase: %v", err)
	}

	reloaded2 := newStubSQLStore(t, db, RetentionConfig{MetricsHours: 168})
	if _, ok := reloaded2.GetNode("n-stale"); ok {
		t.Fatal("stale node resurrected after SQL->Local->SQL round trip")
	}
	if _, ok := reloaded2.GetNode("n-new"); !ok {
		t.Fatal("n-new missing after round trip")
	}
	if ok, _ := reloaded2.ValidateAndConsumeToken("tok-gone"); ok {
		t.Fatal("consumed token resurrected after round trip")
	}
	if ok, err := reloaded2.ValidateAndConsumeToken(liveTok); !ok || err != nil {
		t.Fatalf("live token lost after round trip: ok=%v err=%v", ok, err)
	}
	if len(reloaded2.GetNodeMetricsHistory("n-stale", 0)) != 0 {
		t.Fatal("stale metrics resurrected after round trip")
	}
}
