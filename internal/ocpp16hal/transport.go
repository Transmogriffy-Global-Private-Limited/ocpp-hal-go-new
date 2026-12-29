package ocpp16hal

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
	"github.com/lorenzodonini/ocpp-go/ws"
)

const (
	// outQueueSize is how many messages may wait for one charger. The library
	// sends one command at a time, so a full queue means the charger stopped
	// reading.
	outQueueSize = 64
	// closeWait bounds the close message and any write still in progress when
	// a connection ends, so a dead network cannot hold up the next connection.
	closeWait = time.Second
	// readerWait bounds how long the end of a connection waits for the message
	// being handled at that moment.
	readerWait = 2 * time.Second
)

// chargerSocket is one open charger connection. Its ID is the charger's OCPP
// identity for both address forms (/identity and /identity/serial).
type chargerSocket struct {
	conn     *websocket.Conn
	identity string
	serial   string
	tls      *tls.ConnectionState
	// replaced says this connection took over from one that was still open.
	replaced bool

	out      chan []byte
	pong     chan []byte
	stop     chan struct{}
	stopOnce sync.Once
	closeErr websocket.CloseError
	readDone chan struct{}
	// ended closes once the disconnected handler has returned and the
	// connection is out of the table.
	ended chan struct{}
}

func (c *chargerSocket) ID() string                               { return c.identity }
func (c *chargerSocket) RemoteAddr() net.Addr                     { return c.conn.RemoteAddr() }
func (c *chargerSocket) TLSConnectionState() *tls.ConnectionState { return c.tls }

// close asks the connection to end and reports whether this call was the
// first to ask.
func (c *chargerSocket) close(reason websocket.CloseError) bool {
	first := false
	c.stopOnce.Do(func() {
		first = true
		c.closeErr = reason
		close(c.stop)
		time.AfterFunc(closeWait, func() { _ = c.conn.Close() })
	})
	return first
}

// chargerTransport is the websocket server under ocpp-go. The library still
// owns all OCPP framing and handling; only its socket server is replaced,
// because ocpp-go v0.19.0 refuses a second connection with the same identity
// and can stop answering every charger when one drops while it is written to.
//
// The newest admitted connection of a charger always wins. The older one is
// closed and fully cleaned up before the new one starts. There is on purpose
// no limit on how often a charger may reconnect: a charger on a poor network
// must never be locked out.
type chargerTransport struct {
	mu    sync.Mutex
	open  map[string]*chargerSocket
	turns map[string]*turn
	// stopped refuses connections that arrive during shutdown.
	stopped bool
	addr    *net.TCPAddr

	server    *http.Server
	upgrader  websocket.Upgrader
	timeouts  ws.ServerTimeoutConfig
	errs      chan error
	check     func(string, *http.Request) bool
	basicAuth func(string, string) bool
	onMessage func(ws.Channel, []byte) error
	onNew     func(ws.Channel)
	onEnd     func(ws.Channel)
}

// turn lets one connection of a charger start at a time. newest is the last
// ticket handed out.
type turn struct {
	mu      sync.Mutex
	waiting int
	newest  uint64
}

func newChargerTransport() *chargerTransport {
	return &chargerTransport{
		open:     map[string]*chargerSocket{},
		turns:    map[string]*turn{},
		server:   &http.Server{},
		timeouts: ws.NewServerTimeoutConfig(),
		errs:     make(chan error, 64),
	}
}

func (t *chargerTransport) SetMessageHandler(h func(ws.Channel, []byte) error) { t.onMessage = h }
func (t *chargerTransport) SetNewClientHandler(h func(ws.Channel))             { t.onNew = h }
func (t *chargerTransport) SetDisconnectedClientHandler(h func(ws.Channel))    { t.onEnd = h }
func (t *chargerTransport) SetTimeoutConfig(config ws.ServerTimeoutConfig)     { t.timeouts = config }
func (t *chargerTransport) SetBasicAuthHandler(h func(string, string) bool)    { t.basicAuth = h }
func (t *chargerTransport) SetCheckOriginHandler(h func(*http.Request) bool) {
	t.upgrader.CheckOrigin = h
}
func (t *chargerTransport) SetCheckClientHandler(h func(string, *http.Request) bool) { t.check = h }

func (t *chargerTransport) AddSupportedSubprotocol(protocol string) {
	for _, known := range t.upgrader.Subprotocols {
		if known == protocol {
			return
		}
	}
	t.upgrader.Subprotocols = append(t.upgrader.Subprotocols, protocol)
}

// Connections exists for the library's interface, which returns its own socket
// type. Nothing in the library or the HAL calls it.
func (t *chargerTransport) Connections(string) *ws.WebSocket { return nil }

func (t *chargerTransport) Addr() *net.TCPAddr {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.addr
}

func (t *chargerTransport) Errors() <-chan error { return t.errs }

// report never blocks: an unread error must not hold up a charger.
func (t *chargerTransport) report(err error) {
	select {
	case t.errs <- err:
	default:
	}
}

func (t *chargerTransport) Start(port int, listenPath string) {
	router := mux.NewRouter()
	router.HandleFunc(listenPath, t.handle)
	t.server.Handler = router
	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		t.report(fmt.Errorf("failed to listen: %w", err))
		return
	}
	t.mu.Lock()
	t.addr, _ = listener.Addr().(*net.TCPAddr)
	t.mu.Unlock()
	if err := t.server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		t.report(fmt.Errorf("failed to listen: %w", err))
	}
}

func (t *chargerTransport) Stop() {
	t.mu.Lock()
	t.stopped = true
	for _, c := range t.open {
		c.close(websocket.CloseError{Code: websocket.CloseNormalClosure})
	}
	t.mu.Unlock()
	if err := t.server.Shutdown(context.Background()); err != nil {
		t.report(fmt.Errorf("shutdown failed: %w", err))
	}
}

func (t *chargerTransport) find(id string) (*chargerSocket, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if c := t.open[id]; c != nil {
		return c, nil
	}
	return nil, fmt.Errorf("no open connection with id %s", id)
}

func (t *chargerTransport) StopConnection(id string, reason websocket.CloseError) error {
	c, err := t.find(id)
	if err != nil {
		return err
	}
	c.close(reason)
	return nil
}

// Write queues one message. It never waits for the network.
func (t *chargerTransport) Write(id string, data []byte) error {
	c, err := t.find(id)
	if err != nil {
		return err
	}
	select {
	case <-c.stop:
		return fmt.Errorf("connection %s is closing", id)
	default:
	}
	select {
	case c.out <- data:
		return nil
	default:
		c.close(websocket.CloseError{Code: websocket.CloseTryAgainLater, Text: "messages are not being read"})
		return fmt.Errorf("connection %s does not read its messages", id)
	}
}

// takeTurn waits until no other connection of this charger is starting. It
// reports false when a newer connection is already waiting behind this one.
func (t *chargerTransport) takeTurn(identity string) (bool, func()) {
	t.mu.Lock()
	w := t.turns[identity]
	if w == nil {
		w = &turn{}
		t.turns[identity] = w
	}
	w.waiting++
	w.newest++
	ticket := w.newest
	t.mu.Unlock()

	w.mu.Lock()
	t.mu.Lock()
	newest := ticket == w.newest
	t.mu.Unlock()
	return newest, func() {
		w.mu.Unlock()
		t.mu.Lock()
		if w.waiting--; w.waiting == 0 {
			delete(t.turns, identity)
		}
		t.mu.Unlock()
	}
}

func refuse(conn *websocket.Conn, code int, text string) {
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, text), time.Now().Add(closeWait))
	_ = conn.Close()
}

const replacedText = "replaced by a newer connection"

func (t *chargerTransport) handle(w http.ResponseWriter, r *http.Request) {
	if t.basicAuth != nil {
		username, password, ok := r.BasicAuth()
		if !ok || !t.basicAuth(username, password) {
			t.report(errors.New("basic auth failed: credentials invalid"))
			w.Header().Set("WWW-Authenticate", `Basic realm="Restricted"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
	}
	// The admission check comes first, so a wrong address can never close
	// anyone's connection.
	last := path.Base(r.URL.Path)
	identity, serial, ok := parseChargerIdentityPath(r, last)
	if !ok || (t.check != nil && !t.check(last, r)) {
		t.report(errors.New("client validation: invalid client"))
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	conn, err := t.upgrader.Upgrade(w, r, nil)
	if err != nil {
		t.report(fmt.Errorf("upgrade failed: %w", err))
		return
	}
	if conn.Subprotocol() == "" {
		t.report(fmt.Errorf("unsupported subprotocols %v for new client %s", websocket.Subprotocols(r), identity))
		refuse(conn, websocket.CloseProtocolError, "invalid or unsupported subprotocol")
		return
	}

	newest, done := t.takeTurn(identity)
	defer done()
	if !newest {
		refuse(conn, websocket.ClosePolicyViolation, replacedText)
		return
	}
	c := &chargerSocket{
		conn: conn, identity: identity, serial: serial, tls: r.TLS,
		out: make(chan []byte, outQueueSize), pong: make(chan []byte, 1),
		stop: make(chan struct{}), readDone: make(chan struct{}), ended: make(chan struct{}),
	}
	if old, err := t.find(identity); err == nil {
		c.replaced = old.close(websocket.CloseError{Code: websocket.ClosePolicyViolation, Text: replacedText})
		<-old.ended
	}
	t.mu.Lock()
	if t.stopped {
		t.mu.Unlock()
		refuse(conn, websocket.CloseGoingAway, "shutting down")
		return
	}
	t.open[identity] = c
	t.mu.Unlock()
	// The charger is registered before its first message is read.
	if t.onNew != nil {
		t.onNew(c)
	}
	go t.read(c)
	go t.write(c)
}

func (t *chargerTransport) read(c *chargerSocket) {
	defer close(c.readDone)
	extend := func() {
		deadline := time.Time{}
		if t.timeouts.PingWait > 0 {
			deadline = time.Now().Add(t.timeouts.PingWait)
		}
		_ = c.conn.SetReadDeadline(deadline)
	}
	c.conn.SetPingHandler(func(data string) error {
		select {
		case c.pong <- []byte(data):
		default: // one answer is already waiting
		}
		extend()
		return nil
	})
	extend()
	for {
		_, message, err := c.conn.ReadMessage()
		if err != nil {
			// The first to ask for the end knows the reason; anything read
			// after that is only its echo.
			if c.close(websocket.CloseError{Code: websocket.CloseNormalClosure}) &&
				websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure, websocket.CloseNormalClosure) {
				t.report(fmt.Errorf("read failed unexpectedly for %s: %w", c.identity, err))
			}
			return
		}
		if t.onMessage != nil {
			if err := t.onMessage(c, message); err != nil {
				t.report(fmt.Errorf("handling failed for %s: %w", c.identity, err))
			}
		}
		extend()
	}
}

// write is the only writer of the connection and the only place that ends it.
func (t *chargerTransport) write(c *chargerSocket) {
	send := func(kind int, data []byte) {
		_ = c.conn.SetWriteDeadline(time.Now().Add(t.timeouts.WriteWait))
		if err := c.conn.WriteMessage(kind, data); err != nil &&
			c.close(websocket.CloseError{Code: websocket.CloseNormalClosure}) {
			t.report(fmt.Errorf("write failed for %s: %w", c.identity, err))
		}
	}
	for {
		select {
		case <-c.stop:
			t.end(c)
			return
		case data := <-c.out:
			send(websocket.TextMessage, data)
		case data := <-c.pong:
			send(websocket.PongMessage, data)
		}
	}
}

func (t *chargerTransport) end(c *chargerSocket) {
	refuse(c.conn, c.closeErr.Code, c.closeErr.Text)
	select {
	case <-c.readDone:
	case <-time.After(readerWait):
	}
	if t.onEnd != nil {
		t.onEnd(c)
	}
	t.mu.Lock()
	delete(t.open, c.identity)
	t.mu.Unlock()
	close(c.ended)
}
