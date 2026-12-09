package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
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

type lspRange struct {
	Start position `json:"start"`
	End   position `json:"end"`
}

type command struct {
	Title     string `json:"title"`
	Command   string `json:"command"`
	Arguments []any  `json:"arguments"`
}

// connection is one line of sqls' showConnections output.
type connection struct {
	index               int // 1-based, what switchConnections takes
	driver, alias, desc string
}

func (c connection) label() string {
	if c.alias != "" {
		return fmt.Sprintf("%s (%s)", c.alias, c.driver)
	}
	return fmt.Sprintf("%s %s", c.driver, c.desc)
}

// Commands sqls advertises; Zed only executes advertised commands, so the
// proxy reuses these names and only rewrites their arguments.
const (
	cmdExecute   = "executeQuery"
	cmdSwitch    = "switchConnections"
	cmdTables    = "showTables"
	cmdDatabases = "showDatabases"
	cmdConns     = "showConnections"
)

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
	resultsPath    string

	mu      sync.Mutex
	docs    map[string]string // uri -> full text (sqls uses full sync)
	pending map[string]chan message
	nextID  int
	active  int    // 1-based index of the sqls connection in use
	initID  string // id of Zed's initialize request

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

func newProxy(client, server io.Writer, resultsPath string) *proxy {
	return &proxy{
		client:      &conn{w: client},
		server:      &conn{w: server},
		resultsPath: resultsPath,
		docs:        map[string]string{},
		pending:     map[string]chan message{},
		active:      1,
		passwords:   map[string]string{},
		databases:   map[string]string{},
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
		if json.Unmarshal(raw, &m) == nil && m.Method == "" {
			if p.deliver(m) {
				continue
			}
			p.mu.Lock()
			isInit := string(m.ID) == p.initID
			p.mu.Unlock()
			if isInit {
				raw = advertiseCommands(raw)
			}
		}
		p.client.send(raw)
	}
}

// intercept handles a message from Zed and reports whether it was consumed.
func (p *proxy) intercept(m message) bool {
	switch m.Method {
	case "":
		return p.deliver(m)
	case "initialize":
		p.mu.Lock()
		p.initID = string(m.ID)
		p.mu.Unlock()
	case "textDocument/didOpen", "textDocument/didChange", "textDocument/didClose":
		p.track(m.Method, m.Params)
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
	case "textDocument/codeAction":
		go func() { res, err := p.codeActions(m.Params); p.reply(m.ID, res, err) }()
		return true
	case "workspace/executeCommand":
		var ps struct {
			Command   string `json:"command"`
			Arguments []any  `json:"arguments"`
		}
		json.Unmarshal(m.Params, &ps)
		switch ps.Command {
		case cmdExecute, cmdSwitch, cmdTables, cmdDatabases:
			go func() { res, err := p.execute(ps.Command, ps.Arguments); p.reply(m.ID, res, err) }()
			return true
		}
	}
	return false
}

// applySession points sqls at the panel's connection and database, so completion matches it.
// It runs on the client pump, so Zed's next message waits for the switch; selections change
// rarely.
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
	index := aliasIndex(p.config, s.Connection)
	p.mu.Unlock()
	if config != nil {
		p.notify(p.server, "workspace/didChangeConfiguration", config)
	}
	// Switching reconnects, which picks up the rewritten connection string.
	if _, err := p.sqls(cmdSwitch, []any{s.Connection}, nil); err != nil {
		p.notify(p.client, "window/showMessage", map[string]any{"type": 1, "message": "zsql: " + err.Error()})
		return
	}
	if index > 0 {
		p.mu.Lock()
		p.active = index
		p.mu.Unlock()
	}
}

// aliasIndex is the 1-based position of alias in the sqls config, or 0.
func aliasIndex(config json.RawMessage, alias string) int {
	var ps struct {
		Settings struct {
			Sqls struct {
				Connections []struct{ Alias string } `json:"connections"`
			} `json:"sqls"`
		} `json:"settings"`
	}
	json.Unmarshal(config, &ps)
	for i, c := range ps.Settings.Sqls.Connections {
		if c.Alias == alias {
			return i + 1
		}
	}
	return 0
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

// advertiseCommands adds the commands the proxy handles to sqls' initialize
// result: sqls advertises none, and Zed drops unadvertised code-action commands.
func advertiseCommands(raw []byte) []byte {
	var m struct {
		ID     json.RawMessage `json:"id"`
		Result map[string]any  `json:"result"`
	}
	if json.Unmarshal(raw, &m) != nil || m.Result == nil {
		return raw
	}
	caps, _ := m.Result["capabilities"].(map[string]any)
	if caps == nil {
		return raw
	}
	caps["executeCommandProvider"] = map[string]any{"commands": []string{cmdExecute, cmdSwitch, cmdTables, cmdDatabases}}
	out, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": m.Result})
	if err != nil {
		return raw
	}
	return out
}

func (p *proxy) track(method string, params json.RawMessage) {
	var ps struct {
		TextDocument struct {
			URI  string `json:"uri"`
			Text string `json:"text"`
		} `json:"textDocument"`
		ContentChanges []struct {
			Text string `json:"text"`
		} `json:"contentChanges"`
	}
	if json.Unmarshal(params, &ps) != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	uri := ps.TextDocument.URI
	switch method {
	case "textDocument/didOpen":
		p.docs[uri] = ps.TextDocument.Text
	case "textDocument/didChange":
		if n := len(ps.ContentChanges); n > 0 {
			p.docs[uri] = ps.ContentChanges[n-1].Text
		}
	case "textDocument/didClose":
		delete(p.docs, uri)
	}
}

// deliver routes a response to a request the proxy itself sent.
func (p *proxy) deliver(m message) bool {
	id := string(m.ID)
	if !strings.HasPrefix(id, `"zsql-`) {
		return false
	}
	p.mu.Lock()
	ch := p.pending[id]
	delete(p.pending, id)
	p.mu.Unlock()
	if ch != nil {
		ch <- m
	}
	return true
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

// sqls runs an sqls command and returns its text result.
func (p *proxy) sqls(cmd string, args []any, r *lspRange) (string, error) {
	params := map[string]any{"command": cmd, "arguments": args}
	if r != nil {
		params["range"] = r
	}
	raw, err := p.call(p.server, "workspace/executeCommand", params)
	if err != nil {
		return "", err
	}
	var s string
	json.Unmarshal(raw, &s) // null result (e.g. switchConnections) leaves s empty
	return s, nil
}

func (p *proxy) notify(c *conn, method string, params any) {
	raw, _ := json.Marshal(params)
	c.sendMessage(message{Method: method, Params: raw})
}

func (p *proxy) reply(id json.RawMessage, result any, err error) {
	m := message{ID: id}
	if err != nil {
		m.Error = &rpcError{Code: -32603, Message: err.Error()}
	} else if m.Result, err = json.Marshal(result); err != nil {
		m.Error = &rpcError{Code: -32603, Message: err.Error()}
	}
	p.client.sendMessage(m)
}

func (p *proxy) connections() ([]connection, error) {
	out, err := p.sqls(cmdConns, []any{}, nil)
	if err != nil {
		return nil, err
	}
	return parseConnections(out), nil
}

// parseConnections parses "index driver alias desc" lines; alias may be empty.
func parseConnections(out string) []connection {
	var conns []connection
	for _, line := range strings.Split(out, "\n") {
		f := strings.SplitN(line, " ", 4)
		if len(f) < 4 {
			continue
		}
		i, err := strconv.Atoi(f[0])
		if err != nil {
			continue
		}
		conns = append(conns, connection{index: i, driver: f[1], alias: f[2], desc: f[3]})
	}
	return conns
}

func (p *proxy) codeActions(params json.RawMessage) ([]command, error) {
	var ps struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Range   lspRange `json:"range"`
		Context struct {
			Only []string `json:"only"`
		} `json:"context"`
	}
	if err := json.Unmarshal(params, &ps); err != nil {
		return nil, err
	}
	// Kind-filtered requests come from automation such as code actions on
	// format; never offer to run SQL there.
	if len(ps.Context.Only) > 0 {
		return []command{}, nil
	}
	uri, r := ps.TextDocument.URI, ps.Range
	title := "Execute selection"
	if r.Start == r.End {
		p.mu.Lock()
		r = block(p.docs[uri], r.Start.Line)
		p.mu.Unlock()
		title = "Execute query"
	}
	cmds := []command{
		{title, cmdExecute, []any{uri, r.Start.Line, r.Start.Character, r.End.Line, r.End.Character}},
	}
	conns, err := p.connections()
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	active := p.active
	p.mu.Unlock()
	for _, c := range conns {
		if c.index != active {
			cmds = append(cmds, command{"Use connection: " + c.label(), cmdSwitch, []any{strconv.Itoa(c.index)}})
		}
	}
	return append(cmds,
		command{"Show tables", cmdTables, []any{}},
		command{"Show databases", cmdDatabases, []any{}},
	), nil
}

func (p *proxy) execute(cmd string, args []any) (any, error) {
	var heading string
	var out string
	var err error
	switch cmd {
	case cmdSwitch:
		if _, err = p.sqls(cmd, args, nil); err != nil {
			return nil, err
		}
		i, _ := strconv.Atoi(fmt.Sprint(args[0]))
		p.mu.Lock()
		p.active = i
		p.mu.Unlock()
		label, _ := p.activeLabel()
		p.notify(p.client, "window/showMessage", map[string]any{"type": 3, "message": "zsql: using " + label})
		return nil, nil
	case cmdExecute:
		uri, r, perr := executeArgs(args)
		if perr != nil {
			return nil, perr
		}
		p.mu.Lock()
		heading = commentLines(rangeText(p.docs[uri], r))
		p.mu.Unlock()
		out, err = p.sqls(cmd, []any{uri}, &r)
		if err == nil && ddl.MatchString(heading) {
			p.refreshSchema()
		}
	default:
		heading = "-- " + cmd
		out, err = p.sqls(cmd, []any{}, nil)
	}
	if err != nil {
		out = "ERROR: " + err.Error()
	}
	label, lerr := p.activeLabel()
	if lerr != nil {
		label = "?"
	}
	doc := fmt.Sprintf("-- %s · %s\n%s\n\n%s\n", label, time.Now().Format("15:04:05"), heading, strings.TrimRight(out, "\n"))
	if werr := os.WriteFile(p.resultsPath, []byte(doc), 0o600); werr != nil {
		return nil, werr
	}
	u := url.URL{Scheme: "file", Path: p.resultsPath}
	_, serr := p.call(p.client, "window/showDocument", map[string]any{"uri": u.String(), "takeFocus": false})
	return nil, serr
}

// shortcut: keyword match on the query text, may refresh needlessly when a
// keyword sits in a string; parse statements if that ever costs too much.
var ddl = regexp.MustCompile(`(?i)\b(create|alter|drop|rename)\b`)

// refreshSchema reconnects to the active connection, the only way sqls
// rebuilds the table/column cache that completion reads.
func (p *proxy) refreshSchema() {
	p.mu.Lock()
	i := p.active
	p.mu.Unlock()
	p.sqls(cmdSwitch, []any{strconv.Itoa(i)}, nil)
}

func (p *proxy) activeLabel() (string, error) {
	conns, err := p.connections()
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range conns {
		if c.index == p.active {
			return c.label(), nil
		}
	}
	return "no connection", nil
}

func executeArgs(args []any) (string, lspRange, error) {
	var r lspRange
	if len(args) != 5 {
		return "", r, errors.New("executeQuery: expected [uri, startLine, startChar, endLine, endChar]")
	}
	uri, ok := args[0].(string)
	n := make([]int, 4)
	for i := range n {
		f, isNum := args[i+1].(float64)
		ok = ok && isNum
		n[i] = int(f)
	}
	if !ok {
		return "", r, errors.New("executeQuery: malformed arguments")
	}
	return uri, lspRange{position{n[0], n[1]}, position{n[2], n[3]}}, nil
}

// block returns the range of the blank-line-delimited block containing line,
// so "Execute query" without a selection runs one block, never the whole file.
func block(text string, line int) lspRange {
	lines := strings.Split(text, "\n")
	blank := func(i int) bool { return strings.TrimSpace(lines[i]) == "" }
	if line < 0 || line >= len(lines) || blank(line) {
		return lspRange{position{line, 0}, position{line, 0}}
	}
	start, end := line, line
	for start > 0 && !blank(start-1) {
		start--
	}
	for end < len(lines)-1 && !blank(end+1) {
		end++
	}
	return lspRange{position{start, 0}, position{end, utf16Len(strings.TrimSuffix(lines[end], "\r"))}}
}

func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

// rangeText extracts r from text, with LSP's UTF-16 character offsets.
func rangeText(text string, r lspRange) string {
	lines := strings.Split(text, "\n")
	var b strings.Builder
	for i := r.Start.Line; i <= r.End.Line && i < len(lines); i++ {
		u := utf16.Encode([]rune(strings.TrimSuffix(lines[i], "\r")))
		from, to := 0, len(u)
		if i == r.Start.Line {
			from = min(r.Start.Character, len(u))
		}
		if i == r.End.Line {
			to = min(r.End.Character, len(u))
		}
		if from < to {
			b.WriteString(string(utf16.Decode(u[from:to])))
		}
		if i < r.End.Line {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func commentLines(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "-- (empty query)"
	}
	return "-- " + strings.ReplaceAll(s, "\n", "\n-- ")
}
