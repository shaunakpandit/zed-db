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
		case m.Method != "" && m.ID != nil: // request to Zed: configuration...
			c.w.sendMessage(message{ID: m.ID, Result: json.RawMessage(`null`)})
		case m.Method == "" && string(m.ID) == string(id):
			if m.Error != nil {
				c.t.Fatalf("%s: %s", method, m.Error.Message)
			}
			return m.Result
		}
	}
}

// startProxy runs sqls behind a proxy and returns a client playing Zed, initialized in dir.
func startProxy(t *testing.T, dir string) (*testClient, *proxy) {
	t.Helper()
	sqlsPath, err := exec.LookPath("sqls")
	if err != nil {
		t.Skip("sqls not on PATH")
	}
	sqls := exec.Command(sqlsPath)
	toSqls, _ := sqls.StdinPipe()
	fromSqls, _ := sqls.StdoutPipe()
	if err := sqls.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqls.Process.Kill(); sqls.Wait() })
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := newProxy(outW, toSqls)
	go p.pumpClient(inR)
	go p.pumpServer(fromSqls)
	c := &testClient{t: t, w: &conn{w: inW}, r: bufio.NewReader(outR)}
	root := url.URL{Scheme: "file", Path: dir}
	c.request("initialize", map[string]any{"processId": nil, "rootUri": root.String(), "capabilities": map[string]any{}})
	c.notify("initialized", map[string]any{})
	return c, p
}

func (c *testClient) open(uri, text string) {
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{
		"uri": uri, "languageId": "sql", "version": 1, "text": text,
	}})
}

func (c *testClient) complete(uri string, at position) string {
	c.t.Helper()
	return string(c.request("textDocument/completion", map[string]any{
		"textDocument": map[string]any{"uri": uri}, "position": at,
	}))
}

// The Database panel's zsql/session switches sqls' connection, so completion follows it.
func TestSessionSwitchesConnection(t *testing.T) {
	dir := t.TempDir()
	c, p := startProxy(t, dir)
	c.request("workspace/didChangeConfiguration", map[string]any{"settings": map[string]any{"sqls": map[string]any{
		"connections": []map[string]any{
			{"alias": "main", "driver": "sqlite3", "dataSourceName": filepath.Join(dir, "main.db")},
			{"alias": "other", "driver": "sqlite3", "dataSourceName": filepath.Join(dir, "other.db")},
		},
	}}})
	setup := (&url.URL{Scheme: "file", Path: filepath.Join(dir, "setup.sql")}).String()
	query := (&url.URL{Scheme: "file", Path: filepath.Join(dir, "query.sql")}).String()
	createIn := func(connection, table string) {
		t.Helper()
		c.notify("zsql/session", map[string]any{"connection": connection, "database": ""})
		c.open(setup, "create table "+table+" (id integer);")
		// Commands Zed would send pass through to sqls unchanged.
		c.request("workspace/executeCommand", map[string]any{"command": "executeQuery", "arguments": []any{setup}})
		c.notify("textDocument/didClose", map[string]any{"textDocument": map[string]any{"uri": setup}})
	}
	createIn("main", "only_in_main")
	createIn("other", "only_in_other")

	password := "unused by sqlite"
	c.notify("zsql/session", map[string]any{"connection": "other", "database": "", "password": password})
	c.open(query, "select * from ")
	if got := c.complete(query, position{0, 14}); !strings.Contains(got, `"only_in_other"`) || strings.Contains(got, `"only_in_main"`) {
		t.Fatalf("completion on other: %s", got)
	}
	c.notify("zsql/session", map[string]any{"connection": "main", "database": ""})
	if got := c.complete(query, position{0, 14}); !strings.Contains(got, `"only_in_main"`) || strings.Contains(got, `"only_in_other"`) {
		t.Fatalf("completion on main: %s", got)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.passwords["other"] != password {
		t.Fatalf("password not kept: %v", p.passwords)
	}
}

// Against a real MySQL that needs a password: ZSQL_TEST_MYSQL is an sqls connection string
// without one, ZSQL_TEST_MYSQL_PASSWORD the password, and database "zsql_completion" (with a
// table "zsql_only_here") must not be the string's own database.
func TestSessionPasswordAndDatabaseOnMySQL(t *testing.T) {
	dsn, password := os.Getenv("ZSQL_TEST_MYSQL"), os.Getenv("ZSQL_TEST_MYSQL_PASSWORD")
	if dsn == "" || password == "" {
		t.Skip("set ZSQL_TEST_MYSQL and ZSQL_TEST_MYSQL_PASSWORD")
	}
	dir := t.TempDir()
	c, _ := startProxy(t, dir)
	c.request("workspace/didChangeConfiguration", map[string]any{"settings": map[string]any{"sqls": map[string]any{
		"connections": []map[string]any{
			{"alias": "notes", "driver": "sqlite3", "dataSourceName": filepath.Join(dir, "notes.db")},
			{"alias": "shop", "driver": "mysql", "dataSourceName": dsn},
		},
	}}})
	uri := (&url.URL{Scheme: "file", Path: filepath.Join(dir, "q.sql")}).String()
	c.open(uri, "select * from ")
	c.notify("zsql/session", map[string]any{"connection": "shop", "database": "zsql_completion", "password": password})
	if got := c.complete(uri, position{0, 14}); !strings.Contains(got, `"zsql_only_here"`) {
		t.Fatalf("completion lacks zsql_completion's table: %s", got)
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
