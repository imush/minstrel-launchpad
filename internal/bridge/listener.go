package bridge

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Listener serves the bridge on a port that can be changed while it runs,
// from the console.
type Listener struct {
	b *Bridge

	mu   sync.Mutex
	srv  *http.Server
	port int
}

// NewListener serves b once Listen is called.
func NewListener(b *Bridge) *Listener { return &Listener{b: b} }

// Listen serves the bridge at addr (":7445"), replacing any earlier
// listener once the new one is open, so a port that's taken leaves the
// old one working.
func (l *Listener) Listen(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           l.b,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(l.b.Log.Handler(), slog.LevelDebug),
	}
	go func() { _ = srv.Serve(ln) }()
	_, p, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(p)
	l.mu.Lock()
	old := l.srv
	l.srv, l.port = srv, port
	l.mu.Unlock()
	l.b.SetOrigin(OriginFor(ln))
	if old != nil {
		_ = old.Close()
	}
	return nil
}

// SetPort moves the bridge to another port. Players holding links to the
// old one lose them; browsing again gives new ones.
func (l *Listener) SetPort(port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("port must be between 1 and 65535")
	}
	if port == l.Port() {
		return nil
	}
	if err := l.Listen(":" + strconv.Itoa(port)); err != nil {
		return fmt.Errorf("can't use port %d: %w", port, err)
	}
	l.b.Log.Info("subsonic bridge moved", "port", port)
	return nil
}

// Port is the port served now, or 0.
func (l *Listener) Port() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.port
}

// Close stops serving.
func (l *Listener) Close() error {
	l.mu.Lock()
	srv := l.srv
	l.srv, l.port = nil, 0
	l.mu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Close()
}
