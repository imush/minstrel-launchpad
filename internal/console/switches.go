package console

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/imush/minstrel-launchpad/internal/audioflow"
	"github.com/imush/minstrel-launchpad/internal/discovery"
	"github.com/imush/minstrel-launchpad/internal/settings"
)

// Speakers is what the console needs for speaker switches; nil when the
// launchpad doesn't look for them.
type Speakers struct {
	Finder  *audioflow.Finder
	Client  *audioflow.Client
	Players *discovery.Players
}

// switches lists the speaker switches found, what each is linked to and
// its rooms, with the players at home to link them to. Slow the first
// time: players are searched for on demand.
func (c *Console) switches(w http.ResponseWriter, r *http.Request) {
	if c.Speakers == nil {
		http.NotFound(w, r)
		return
	}
	set, err := c.Settings.Load()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	type row struct {
		audioflow.Switch
		// Found: answered just now; otherwise only the link is known.
		Found      bool   `json:"found"`
		Error      string `json:"error,omitempty"`
		Player     string `json:"player,omitempty"`
		PlayerName string `json:"playerName,omitempty"`
	}
	rows := []row{}
	linked := map[string]settings.SpeakerSwitch{}
	for _, l := range set.SpeakerSwitches {
		linked[l.Serial] = l
	}
	for _, p := range c.Speakers.Finder.Found() {
		rw := row{Switch: audioflow.Switch{Serial: p.Serial, Model: p.Model}}
		if addr, ok := c.Speakers.Finder.Addr(p.Serial); ok {
			rw.Addr = addr
			if sw, err := c.Speakers.Client.Get(ctx, addr); err != nil {
				rw.Error = "doesn't answer: " + err.Error()
			} else {
				rw.Switch, rw.Found = sw, true
			}
		}
		l := linked[p.Serial]
		rw.Player, rw.PlayerName = l.Player, l.PlayerName
		delete(linked, p.Serial)
		rows = append(rows, rw)
	}
	for _, l := range set.SpeakerSwitches {
		if _, gone := linked[l.Serial]; gone {
			rows = append(rows, row{Switch: audioflow.Switch{Serial: l.Serial}, Player: l.Player, PlayerName: l.PlayerName,
				Error: "not on the network now"})
		}
	}
	players := c.Speakers.Players.List(ctx)
	if players == nil {
		players = []discovery.Player{}
	}
	writeJSON(w, map[string]any{"switches": rows, "players": players})
}

// linkSwitch says which player feeds a switch; an empty player unlinks it.
func (c *Console) linkSwitch(w http.ResponseWriter, r *http.Request) {
	if c.Speakers == nil {
		http.NotFound(w, r)
		return
	}
	serial := strings.TrimSpace(r.PathValue("serial"))
	var req struct {
		Player     string `json:"player"`
		PlayerName string `json:"playerName"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if serial == "" || len(serial) > 32 || len(req.Player) > 200 || len(req.PlayerName) > 200 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	set, err := c.Settings.Load()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	set.SpeakerSwitches = slices.DeleteFunc(set.SpeakerSwitches, func(l settings.SpeakerSwitch) bool { return l.Serial == serial })
	if req.Player != "" {
		set.SpeakerSwitches = append(set.SpeakerSwitches, settings.SpeakerSwitch{
			Serial: serial, Player: req.Player, PlayerName: strings.TrimSpace(req.PlayerName),
		})
	}
	err = c.Settings.Save(set)
	if err == nil {
		c.Log.Info("speaker switch linked", "serial", serial, "player", req.PlayerName)
	}
	respond(w, true, err)
}

func (c *Console) refreshSwitches(w http.ResponseWriter, r *http.Request) {
	if c.Speakers == nil {
		http.NotFound(w, r)
		return
	}
	c.Speakers.Finder.Refresh()
	w.WriteHeader(http.StatusNoContent)
}
