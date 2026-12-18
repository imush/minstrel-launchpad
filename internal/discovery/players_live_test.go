package discovery

import (
	"context"
	"log/slog"
	"os"
	"testing"
)

// TestPlayersLive lists the players on this network. Run with PLAYERS_LIVE=1.
func TestPlayersLive(t *testing.T) {
	if os.Getenv("PLAYERS_LIVE") == "" {
		t.Skip("set PLAYERS_LIVE=1 to list the players on this network")
	}
	for _, p := range NewPlayers(slog.Default()).List(context.Background()) {
		t.Logf("%+v", p)
	}
}
