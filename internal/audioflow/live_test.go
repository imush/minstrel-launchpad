package audioflow

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"
)

// TestLive finds the switches on this network and reads them; it never
// switches anything. Run with AUDIOFLOW_LIVE=1.
func TestLive(t *testing.T) {
	if os.Getenv("AUDIOFLOW_LIVE") == "" {
		t.Skip("set AUDIOFLOW_LIVE=1 to read the switches on this network")
	}
	found := Discover(context.Background(), 3*time.Second, slog.Default())
	if len(found) == 0 {
		t.Fatal("no switch answered")
	}
	for _, p := range found {
		sw, err := NewClient().Get(context.Background(), p.Addr.String())
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%+v", sw)
	}
}
