package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// testClient plays Zed: it sends requests and answers the proxy's requests.
type testClient struct {
	t        *testing.T
	w        *conn
	r        *bufio.Reader
	id       int
	messages []string // window/showMessage texts
}

func (c *testClient) notify(method string, params any) {
	raw, _ := json.Marshal(params)
	c.w.sendMessage(message{Method: method, Params: raw})
}

func (c *testClient) request(method string, params any) json.RawMessage {
	c.t.Helper()
	c.id++
	id := json.RawMessage(fmt.Sprint(c.id))
	raw, _ := json.Marshal(params)
	c.w.sendMessage(message{ID: id, Method: method, Params: raw})
	for {
		b, err := readMessage(c.r)
		if err != nil {
			c.t.Fatalf("%s: %v", method, err)
		}
		var m message
		json.Unmarshal(b, &m)
		switch {
		case m.Method == "window/showMessage":
			var ps struct{ Message string }
			json.Unmarshal(m.Params, &ps)
			c.messages = append(c.messages, ps.Message)
		case m.Method != "" && m.ID != nil: // request to Zed: showDocument, configuration...
			c.w.sendMessage(message{ID: m.ID, Result: json.RawMessage(`null`)})
		case m.Method == "" && string(m.ID) == string(id):
			if m.Error != nil {
				c.t.Fatalf("%s: %s", method, m.Error.Message)
			}
			return m.Result
		}
	}
}

func (c *testClient) codeActions(uri string, r lspRange, only ...string) []command {
	c.t.Helper()
	var cmds []command
	params := map[string]any{"textDocument": map[string]any{"uri": uri}, "range": r, "context": map[string]any{"diagnostics": []any{}}}
	if only != nil {
		params["context"] = map[string]any{"diagnostics": []any{}, "only": only}
	}
	json.Unmarshal(c.request("textDocument/codeAction", params), &cmds)
	return cmds
}

func (c *testClient) run(cmd command) {
	c.t.Helper()
	c.request("workspace/executeCommand", map[string]any{"command": cmd.Command, "arguments": cmd.Arguments})
}

func find(cmds []command, title string) (command, bool) {
	for _, c := range cmds {
		if c.Title == title {
			return c, true
		}
	}
	return command{}, false
}

func at(line int) lspRange { return lspRange{position{line, 0}, position{line, 0}} }

func TestProxyAgainstSqls(t *testing.T) {
	sqlsPath, err := exec.LookPath("sqls")
	if err != nil {
		t.Skip("sqls not on PATH")
	}
	dir := t.TempDir()
	sqls := exec.Command(sqlsPath)
	toSqls, _ := sqls.StdinPipe()
	fromSqls, _ := sqls.StdoutPipe()
	if err := sqls.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqls.Process.Kill(); sqls.Wait() })

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	results := filepath.Join(dir, "results.txt")
	p := newProxy(outW, toSqls, results)
	go p.pumpClient(inR)
	go p.pumpServer(fromSqls)
	c := &testClient{t: t, w: &conn{w: inW}, r: bufio.NewReader(outR)}

	root := url.URL{Scheme: "file", Path: dir}
	var init struct {
		Capabilities struct {
			ExecuteCommandProvider struct{ Commands []string }
		}
	}
	json.Unmarshal(c.request("initialize", map[string]any{"processId": nil, "rootUri": root.String(), "capabilities": map[string]any{}}), &init)
	// Zed drops code-action commands the server does not advertise.
	if got := strings.Join(init.Capabilities.ExecuteCommandProvider.Commands, ","); got != "executeQuery,switchConnections,showTables,showDatabases" {
		t.Fatalf("advertised commands = %q", got)
	}
	c.notify("initialized", map[string]any{})
	c.request("workspace/didChangeConfiguration", map[string]any{"settings": map[string]any{"sqls": map[string]any{
		"connections": []map[string]any{
			{"alias": "main", "driver": "sqlite3", "dataSourceName": filepath.Join(dir, "main.db")},
			{"alias": "other", "driver": "sqlite3", "dataSourceName": filepath.Join(dir, "other.db")},
		},
	}}})

	uri := (&url.URL{Scheme: "file", Path: filepath.Join(dir, "q.sql")}).String()
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{
		"uri": uri, "languageId": "sql", "version": 1,
		"text": "create table users (id integer, email text);\n\ninsert into users values (1, 'a@x');\n\nselect *\nfrom users;\n",
	}})
	runBlock := func(line int) string {
		t.Helper()
		cmds := c.codeActions(uri, at(line))
		if cmds[0].Title != "Execute query" {
			t.Fatalf("first action = %q, want Execute query", cmds[0].Title)
		}
		c.run(cmds[0])
		b, err := os.ReadFile(results)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	runBlock(0)
	runBlock(2)
	out := runBlock(5) // cursor on the second line of a two-line query
	if !strings.Contains(out, "a@x") || !strings.Contains(out, "main (sqlite3)") {
		t.Fatalf("select results missing row or connection label:\n%s", out)
	}
	if strings.Contains(out, "insert") || !strings.Contains(out, "-- select *\n-- from users;") {
		t.Fatalf("ran more than the block under the cursor:\n%s", out)
	}

	// Completion sees the table created above (schema refreshed after DDL).
	c.notify("textDocument/didChange", map[string]any{
		"textDocument":   map[string]any{"uri": uri, "version": 2},
		"contentChanges": []map[string]any{{"text": "select  from users"}},
	})
	completion := string(c.request("textDocument/completion", map[string]any{
		"textDocument": map[string]any{"uri": uri}, "position": position{0, 7},
	}))
	if !strings.Contains(completion, `"email"`) {
		t.Fatalf("completion lacks column email: %s", completion)
	}

	cmds := c.codeActions(uri, lspRange{position{0, 0}, position{0, 6}})
	if cmds[0].Title != "Execute selection" {
		t.Fatalf("selection action = %q", cmds[0].Title)
	}
	if _, ok := find(cmds, "Use connection: main (sqlite3)"); ok {
		t.Fatal("offered to switch to the active connection")
	}
	other, ok := find(cmds, "Use connection: other (sqlite3)")
	if !ok {
		t.Fatalf("no switch action in %+v", cmds)
	}
	c.run(other)
	if len(c.messages) == 0 || c.messages[len(c.messages)-1] != "zsql: using other (sqlite3)" {
		t.Fatalf("messages after switch: %q", c.messages)
	}
	cmds = c.codeActions(uri, at(0))
	if _, ok := find(cmds, "Use connection: main (sqlite3)"); !ok {
		t.Fatal("cannot switch back to main")
	}
	tables, _ := find(cmds, "Show tables")
	c.run(tables)
	if b, _ := os.ReadFile(results); strings.Contains(string(b), "users") || !strings.Contains(string(b), "other (sqlite3)") {
		t.Fatalf("show tables on other db:\n%s", b)
	}

	if cmds := c.codeActions(uri, at(0), "source.fixAll"); len(cmds) != 0 {
		t.Fatalf("kind-filtered request offered %d actions", len(cmds))
	}
}

func TestRangeTextUTF16(t *testing.T) {
	text := "select '😀', 1;\nselect 2;"
	// '😀' is two UTF-16 units, so "1;" starts at character 13.
	if got := rangeText(text, lspRange{position{0, 13}, position{1, 6}}); got != "1;\nselect" {
		t.Fatalf("got %q", got)
	}
}

func TestWithPassword(t *testing.T) {
	for _, tc := range []struct{ driver, dsn, want string }{
		{"mysql", "zsql@tcp(127.0.0.1:3306)/shop", "zsql:p@ss@tcp(127.0.0.1:3306)/shop"},
		{"mysql8", "zsql:old@tcp(db)/shop", "zsql:old@tcp(db)/shop"},
		{"mysql", "tcp(db)/shop", "tcp(db)/shop"},
		{"postgresql", "host=db user=zsql dbname=shop sslmode=disable", `host=db user=zsql dbname=shop sslmode=disable password='p@ss'`},
		{"postgresql", "host=db user=zsql password=old", "host=db user=zsql password=old"},
		{"postgresql", "postgres://zsql@db:5432/shop", "postgres://zsql:p%40ss@db:5432/shop"},
		{"sqlite3", "/tmp/a.db", "/tmp/a.db"},
	} {
		if got := withPassword(tc.driver, tc.dsn, "p@ss"); got != tc.want {
			t.Errorf("withPassword(%s, %q) = %q, want %q", tc.driver, tc.dsn, got, tc.want)
		}
	}
	if got := withPassword("postgresql", "host=db", `it's\`); got != `host=db password='it\'s\\'` {
		t.Errorf("quoting: %q", got)
	}
}

// The Database panel's zsql/session switches sqls' connection (completion and Show tables).
func TestSessionSwitchesConnection(t *testing.T) {
	sqlsPath, err := exec.LookPath("sqls")
	if err != nil {
		t.Skip("sqls not on PATH")
	}
	dir := t.TempDir()
	sqls := exec.Command(sqlsPath)
	toSqls, _ := sqls.StdinPipe()
	fromSqls, _ := sqls.StdoutPipe()
	if err := sqls.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqls.Process.Kill(); sqls.Wait() })
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	results := filepath.Join(dir, "results.txt")
	p := newProxy(outW, toSqls, results)
	go p.pumpClient(inR)
	go p.pumpServer(fromSqls)
	c := &testClient{t: t, w: &conn{w: inW}, r: bufio.NewReader(outR)}

	root := url.URL{Scheme: "file", Path: dir}
	c.request("initialize", map[string]any{"processId": nil, "rootUri": root.String(), "capabilities": map[string]any{}})
	c.notify("initialized", map[string]any{})
	c.request("workspace/didChangeConfiguration", map[string]any{"settings": map[string]any{"sqls": map[string]any{
		"connections": []map[string]any{
			{"alias": "main", "driver": "sqlite3", "dataSourceName": filepath.Join(dir, "main.db")},
			{"alias": "other", "driver": "sqlite3", "dataSourceName": filepath.Join(dir, "other.db")},
		},
	}}})
	uri := (&url.URL{Scheme: "file", Path: filepath.Join(dir, "q.sql")}).String()
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{
		"uri": uri, "languageId": "sql", "version": 1, "text": "create table only_in_other (id integer);\n",
	}})

	showTables := func() string {
		t.Helper()
		tables, _ := find(c.codeActions(uri, at(0)), "Show tables")
		c.run(tables)
		b, _ := os.ReadFile(results)
		return string(b)
	}
	password := "unused by sqlite"
	c.notify("zsql/session", map[string]any{"connection": "other", "database": "", "password": password})
	run, _ := find(c.codeActions(uri, at(0)), "Execute query")
	c.run(run)
	if out := showTables(); !strings.Contains(out, "only_in_other") || !strings.Contains(out, "other (sqlite3)") {
		t.Fatalf("after zsql/session other:\n%s", out)
	}
	c.notify("zsql/session", map[string]any{"connection": "main", "database": ""})
	if out := showTables(); strings.Contains(out, "only_in_other") || !strings.Contains(out, "main (sqlite3)") {
		t.Fatalf("after zsql/session main:\n%s", out)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.passwords["other"] != password {
		t.Fatalf("password not kept: %v", p.passwords)
	}
}

func TestWithDatabase(t *testing.T) {
	for _, tc := range []struct{ driver, dsn, want string }{
		{"mysql", "zsql@tcp(db:3306)/shop?parseTime=true", "zsql@tcp(db:3306)/warehouse?parseTime=true"},
		{"mysql", "zsql@tcp(db:3306)/", "zsql@tcp(db:3306)/warehouse"},
		{"postgresql", "host=db dbname=shop sslmode=disable", "host=db dbname=warehouse sslmode=disable"},
		{"postgresql", "host=db sslmode=disable", "host=db sslmode=disable dbname=warehouse"},
		{"postgresql", "postgres://u@db/shop?sslmode=disable", "postgres://u@db/warehouse?sslmode=disable"},
	} {
		if got := withDatabase(tc.driver, tc.dsn, "warehouse"); got != tc.want {
			t.Errorf("withDatabase(%s, %q) = %q, want %q", tc.driver, tc.dsn, got, tc.want)
		}
	}
}

// Against a real MySQL that needs a password: ZSQL_TEST_MYSQL is an sqls connection string
// without one, ZSQL_TEST_MYSQL_PASSWORD the password, and database "zsql_completion" must not
// be the string's own database.
func TestSessionPasswordAndDatabaseOnMySQL(t *testing.T) {
	dsn, password := os.Getenv("ZSQL_TEST_MYSQL"), os.Getenv("ZSQL_TEST_MYSQL_PASSWORD")
	sqlsPath, err := exec.LookPath("sqls")
	if dsn == "" || password == "" || err != nil {
		t.Skip("set ZSQL_TEST_MYSQL and ZSQL_TEST_MYSQL_PASSWORD, with sqls on PATH")
	}
	dir := t.TempDir()
	sqls := exec.Command(sqlsPath)
	toSqls, _ := sqls.StdinPipe()
	fromSqls, _ := sqls.StdoutPipe()
	if err := sqls.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqls.Process.Kill(); sqls.Wait() })
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := newProxy(outW, toSqls, filepath.Join(dir, "results.txt"))
	go p.pumpClient(inR)
	go p.pumpServer(fromSqls)
	c := &testClient{t: t, w: &conn{w: inW}, r: bufio.NewReader(outR)}
	root := url.URL{Scheme: "file", Path: dir}
	c.request("initialize", map[string]any{"processId": nil, "rootUri": root.String(), "capabilities": map[string]any{}})
	c.notify("initialized", map[string]any{})
	c.request("workspace/didChangeConfiguration", map[string]any{"settings": map[string]any{"sqls": map[string]any{
		"connections": []map[string]any{
			{"alias": "notes", "driver": "sqlite3", "dataSourceName": filepath.Join(dir, "notes.db")},
			{"alias": "shop", "driver": "mysql", "dataSourceName": dsn},
		},
	}}})
	uri := (&url.URL{Scheme: "file", Path: filepath.Join(dir, "q.sql")}).String()
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{
		"uri": uri, "languageId": "sql", "version": 1, "text": "select * from ",
	}})
	c.notify("zsql/session", map[string]any{"connection": "shop", "database": "zsql_completion", "password": password})
	completion := string(c.request("textDocument/completion", map[string]any{
		"textDocument": map[string]any{"uri": uri}, "position": position{0, 14},
	}))
	if !strings.Contains(completion, `"zsql_only_here"`) {
		t.Fatalf("completion lacks zsql_completion's table: %s", completion)
	}
}
