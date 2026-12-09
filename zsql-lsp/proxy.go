package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"sync"
)

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type conn struct {
	mu sync.Mutex
	w  io.Writer
}

func (c *conn) send(raw []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := fmt.Fprintf(c.w, "Content-Length: %d\r\n\r\n", len(raw)); err != nil {
		return err
	}
	_, err := c.w.Write(raw)
	return err
}

func (c *conn) sendMessage(m message) error {
	m.JSONRPC = "2.0"
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return c.send(raw)
}

func readMessage(r *bufio.Reader) ([]byte, error) {
	length := -1
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if v, ok := strings.CutPrefix(line, "Content-Length: "); ok {
			if length, err = strconv.Atoi(v); err != nil {
				return nil, fmt.Errorf("bad Content-Length %q", v)
			}
		}
	}
	if length < 0 {
		return nil, errors.New("message without Content-Length")
	}
	buf := make([]byte, length)
	_, err := io.ReadFull(r, buf)
	return buf, err
}

type proxy struct {
	client, server *conn

	mu      sync.Mutex
	pending map[string]chan message
	nextID  int

	// config is Zed's last workspace/didChangeConfiguration params; passwords and databases
	// come from zsql/session. sqls gets the config with both written into each connection
	// string, because it uses a dataSourceName as is (switchDatabase doesn't apply to one).
	config    json.RawMessage
	passwords map[string]string
	databases map[string]string
}

// session is the zsql/session notification from the Zed fork's Database panel
// (github.com/shaunakpandit/zed): the connection and database it runs against, and that
// connection's password from the system keychain, which settings don't hold.
type session struct {
	Connection string  `json:"connection"`
	Database   string  `json:"database"`
	Password   *string `json:"password"`
}

func newProxy(client, server io.Writer) *proxy {
	return &proxy{
		client:    &conn{w: client},
		server:    &conn{w: server},
		pending:   map[string]chan message{},
		passwords: map[string]string{},
		databases: map[string]string{},
	}
}

// pumpClient reads Zed's messages until EOF.
func (p *proxy) pumpClient(r io.Reader) {
	br := bufio.NewReader(r)
	for {
		raw, err := readMessage(br)
		if err != nil {
			return
		}
		var m message
		if json.Unmarshal(raw, &m) == nil && p.intercept(m) {
			continue
		}
		p.server.send(raw)
	}
}

// pumpServer reads sqls' messages until EOF.
func (p *proxy) pumpServer(r io.Reader) {
	br := bufio.NewReader(r)
	for {
		raw, err := readMessage(br)
		if err != nil {
			return
		}
		var m message
		if json.Unmarshal(raw, &m) == nil && m.Method == "" && p.deliver(m) {
			continue
		}
		p.client.send(raw)
	}
}

// intercept handles a message from Zed and reports whether it was consumed.
func (p *proxy) intercept(m message) bool {
	switch m.Method {
	case "workspace/didChangeConfiguration":
		p.mu.Lock()
		p.config = m.Params
		m.Params = withSession(m.Params, p.passwords, p.databases)
		p.mu.Unlock()
		p.server.sendMessage(m)
		return true
	case "zsql/session":
		var s session
		if json.Unmarshal(m.Params, &s) == nil {
			p.applySession(s)
		}
		return true
	}
	return false
}

// applySession points sqls at the panel's connection and database, so completion matches it.
// It runs on the client pump, so Zed's next message waits for the switch; selections change
// rarely. The panel also resends it after a schema change: reconnecting is how sqls rebuilds
// the table list completion reads.
func (p *proxy) applySession(s session) {
	p.mu.Lock()
	if s.Password != nil {
		p.passwords[s.Connection] = *s.Password
	}
	if s.Database == "" {
		delete(p.databases, s.Connection)
	} else {
		p.databases[s.Connection] = s.Database
	}
	config := withSession(p.config, p.passwords, p.databases)
	p.mu.Unlock()
	if config != nil {
		p.notify(p.server, "workspace/didChangeConfiguration", config)
	}
	// Switching reconnects, which picks up the rewritten connection string.
	if _, err := p.call(p.server, "workspace/executeCommand", map[string]any{
		"command": "switchConnections", "arguments": []any{s.Connection},
	}); err != nil {
		p.notify(p.client, "window/showMessage", map[string]any{"type": 1, "message": "zsql: " + err.Error()})
	}
}

// deliver hands a response to the proxy request waiting for it.
func (p *proxy) deliver(m message) bool {
	p.mu.Lock()
	ch, ok := p.pending[string(m.ID)]
	if ok {
		delete(p.pending, string(m.ID))
	}
	p.mu.Unlock()
	if ok {
		ch <- m
	}
	return ok
}

func (p *proxy) call(c *conn, method string, params any) (json.RawMessage, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.nextID++
	id := fmt.Sprintf(`"zsql-%d"`, p.nextID)
	ch := make(chan message, 1)
	p.pending[id] = ch
	p.mu.Unlock()
	if err := c.sendMessage(message{ID: json.RawMessage(id), Method: method, Params: raw}); err != nil {
		return nil, err
	}
	m := <-ch
	if m.Error != nil {
		return nil, errors.New(m.Error.Message)
	}
	return m.Result, nil
}

func (p *proxy) notify(c *conn, method string, params any) {
	raw, _ := json.Marshal(params)
	c.sendMessage(message{Method: method, Params: raw})
}

// withSession writes each known password and database into its connection's dataSourceName.
func withSession(config json.RawMessage, passwords, databases map[string]string) json.RawMessage {
	if config == nil || len(passwords)+len(databases) == 0 {
		return config
	}
	var params map[string]any
	if json.Unmarshal(config, &params) != nil {
		return config
	}
	settings, _ := params["settings"].(map[string]any)
	sqlsSettings, _ := settings["sqls"].(map[string]any)
	connections, _ := sqlsSettings["connections"].([]any)
	for _, entry := range connections {
		c, _ := entry.(map[string]any)
		alias, _ := c["alias"].(string)
		dsn, _ := c["dataSourceName"].(string)
		if dsn == "" {
			continue
		}
		driver, _ := c["driver"].(string)
		if password, ok := passwords[alias]; ok {
			dsn = withPassword(driver, dsn, password)
		}
		if database, ok := databases[alias]; ok {
			dsn = withDatabase(driver, dsn, database)
		}
		c["dataSourceName"] = dsn
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return config
	}
	return raw
}

// withPassword adds password to a connection string that has none, in the driver's format.
func withPassword(driver, dsn, password string) string {
	switch driver {
	case "mysql", "mysql8", "mysql57", "mysql56":
		// go-sql-driver: user[:password]@address/dbname, split at the last '/' then '@'.
		slash := strings.LastIndex(dsn, "/")
		if slash < 0 {
			return dsn
		}
		at := strings.LastIndex(dsn[:slash], "@")
		if at < 0 || strings.Contains(dsn[:at], ":") {
			return dsn
		}
		return dsn[:at] + ":" + password + dsn[at:]
	case "postgresql":
		if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
			u, err := url.Parse(dsn)
			if err != nil || u.User == nil {
				return dsn
			}
			if _, has := u.User.Password(); has {
				return dsn
			}
			u.User = url.UserPassword(u.User.Username(), password)
			return u.String()
		}
		for _, pair := range strings.Fields(dsn) {
			if strings.HasPrefix(pair, "password=") {
				return dsn
			}
		}
		quoted := strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(password)
		return dsn + " password='" + quoted + "'"
	}
	return dsn
}

// withDatabase points a connection string at database, in the driver's format.
func withDatabase(driver, dsn, database string) string {
	switch driver {
	case "mysql", "mysql8", "mysql57", "mysql56":
		slash := strings.LastIndex(dsn, "/")
		if slash < 0 {
			return dsn
		}
		params := ""
		if q := strings.Index(dsn[slash:], "?"); q >= 0 {
			params = dsn[slash+q:]
		}
		return dsn[:slash+1] + database + params
	case "postgresql":
		if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
			u, err := url.Parse(dsn)
			if err != nil {
				return dsn
			}
			u.Path = "/" + database
			return u.String()
		}
		pairs := strings.Fields(dsn)
		for i, pair := range pairs {
			if strings.HasPrefix(pair, "dbname=") {
				pairs[i] = "dbname=" + database
				return strings.Join(pairs, " ")
			}
		}
		return dsn + " dbname=" + database
	}
	return dsn
}
