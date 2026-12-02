package bridge

import (
	"context"
	"sync"
	"time"

	"github.com/imush/minstrel-launchpad/internal/subsonic"
)

// How often each account's server is checked when nothing else happens.
const checkEvery = 10 * time.Minute

// Status is how an account's server answered last, for the console.
type Status struct {
	// OK is true when the last contact worked.
	OK bool `json:"ok"`
	// Error says what went wrong when it didn't.
	Error string `json:"error,omitempty"`
	// At is when that was.
	At time.Time `json:"at,omitzero"`
	// Server names the software, e.g. "navidrome 0.64.2".
	Server string `json:"server,omitempty"`
	// Songs is the library size, when the server says.
	Songs int `json:"songs,omitempty"`
	// Scanning: the server is reading its library now.
	Scanning bool `json:"scanning,omitempty"`
}

type health struct {
	mu sync.Mutex
	s  Status
}

func (h *health) get() Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.s
}

// failed records an error from any contact: a check, a browse, a stream.
func (h *health) failed(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.s.OK, h.s.Error, h.s.At = false, describe(err), time.Now()
}

// worked records a contact that went through; details from a check stay.
func (h *health) worked() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.s.OK, h.s.Error, h.s.At = true, "", time.Now()
}

func describe(err error) string {
	switch {
	case subsonic.BadCredentials(err):
		return "the server refused the user name or password"
	case err == context.DeadlineExceeded:
		return "no answer from the server"
	}
	return err.Error()
}

// Statuses reports every account's status, by account id.
func (b *Bridge) Statuses() map[string]Status {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make(map[string]Status, len(b.accounts))
	for id, a := range b.accounts {
		out[id] = a.health.get()
	}
	return out
}

// RunChecks checks each account's server now, after every change made with
// Set, and every checkEvery, until ctx ends.
func (b *Bridge) RunChecks(ctx context.Context) {
	tick := time.NewTicker(checkEvery)
	defer tick.Stop()
	for {
		b.mu.RLock()
		list := make([]*account, 0, len(b.accounts))
		for _, a := range b.accounts {
			list = append(list, a)
		}
		b.mu.RUnlock()
		var wg sync.WaitGroup
		for _, a := range list {
			wg.Go(func() { a.check(ctx) })
		}
		wg.Wait()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-b.recheck:
		}
	}
}

func (a *account) check(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	info, err := a.client.Ping(ctx)
	if err != nil {
		a.health.failed(err)
		return
	}
	st, _ := a.client.ScanStatus(ctx) // optional; not every server has it
	a.health.mu.Lock()
	defer a.health.mu.Unlock()
	a.health.s = Status{OK: true, At: time.Now(), Songs: st.Count, Scanning: st.Scanning}
	if info.Type != "" {
		a.health.s.Server = info.Type
		if info.ServerVersion != "" {
			a.health.s.Server += " " + info.ServerVersion
		}
	}
}
