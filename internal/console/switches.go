package console

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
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

// switchMode turns a switch's one-room-at-a-time mode on or off. The app
// follows whatever the switch says.
func (c *Console) switchMode(w http.ResponseWriter, r *http.Request) {
	if c.Speakers == nil {
		http.NotFound(w, r)
		return
	}
	var req struct {
		Exclusive *bool `json:"exclusive"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if req.Exclusive == nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	serial := r.PathValue("serial")
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	addr, ok := c.switchAt(ctx, w, serial)
	if !ok {
		return
	}
	if _, err := c.Speakers.Client.SetExclusive(ctx, addr, *req.Exclusive); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	c.Log.Info("speaker switch mode changed on the console", "serial", serial, "exclusive", *req.Exclusive)
	w.WriteHeader(http.StatusNoContent)
}

// switchRooms turns on exactly the given zones of a switch, from the
// console: the same as its buttons, linked to a player or not.
func (c *Console) switchRooms(w http.ResponseWriter, r *http.Request) {
	if c.Speakers == nil {
		http.NotFound(w, r)
		return
	}
	var req struct {
		On []int `json:"on"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	serial := r.PathValue("serial")
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	addr, ok := c.switchAt(ctx, w, serial)
	if !ok {
		return
	}
	switch _, err := c.Speakers.Client.Set(ctx, addr, req.On); {
	case errors.Is(err, audioflow.ErrSilent), errors.Is(err, audioflow.ErrNoZone):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadGateway)
	default:
		c.Log.Info("rooms switched on the console", "serial", serial, "on", req.On)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (c *Console) refreshSwitches(w http.ResponseWriter, r *http.Request) {
	if c.Speakers == nil {
		http.NotFound(w, r)
		return
	}
	c.Speakers.Finder.Refresh()
	w.WriteHeader(http.StatusNoContent)
}

// switchAt finds the switch with this serial number and checks that it
// still answers there, writing the error if not.
func (c *Console) switchAt(ctx context.Context, w http.ResponseWriter, serial string) (string, bool) {
	addr, ok := c.Speakers.Finder.Addr(serial)
	if !ok {
		http.Error(w, "that switch isn't on the network now", http.StatusNotFound)
		return "", false
	}
	if sw, err := c.Speakers.Client.Get(ctx, addr); err != nil || sw.Serial != serial {
		c.Speakers.Finder.Refresh()
		http.Error(w, "that switch doesn't answer; try Scan now", http.StatusBadGateway)
		return "", false
	}
	return addr, true
}

// configError answers a refused or failed change to a switch's settings.
func configError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, audioflow.ErrBadName), errors.Is(err, audioflow.ErrSilent),
		errors.Is(err, audioflow.ErrNoZone), errors.Is(err, audioflow.ErrLastRoom):
		http.Error(w, err.Error(), http.StatusBadRequest)
	default:
		http.Error(w, err.Error(), http.StatusBadGateway)
	}
}

// renameSwitch sets the name the switch shows in its own app and here.
func (c *Console) renameSwitch(w http.ResponseWriter, r *http.Request) {
	if c.Speakers == nil {
		http.NotFound(w, r)
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	serial := r.PathValue("serial")
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	addr, ok := c.switchAt(ctx, w, serial)
	if !ok {
		return
	}
	if _, err := c.Speakers.Client.Rename(ctx, addr, req.Name); err != nil {
		configError(w, err)
		return
	}
	c.Log.Info("speaker switch renamed on the console", "serial", serial, "name", req.Name)
	w.WriteHeader(http.StatusNoContent)
}

// setZone names a room and says whether it is in use: a room not in use
// can't be chosen, here or in the app.
func (c *Console) setZone(w http.ResponseWriter, r *http.Request) {
	if c.Speakers == nil {
		http.NotFound(w, r)
		return
	}
	var req struct {
		Name    string `json:"name"`
		Enabled *bool  `json:"enabled"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 1 || n > 4 || req.Enabled == nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	serial := r.PathValue("serial")
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	addr, ok := c.switchAt(ctx, w, serial)
	if !ok {
		return
	}
	if _, err := c.Speakers.Client.SetZone(ctx, addr, n, req.Name, *req.Enabled); err != nil {
		configError(w, err)
		return
	}
	c.Log.Info("speaker switch room changed on the console", "serial", serial, "zone", n, "name", req.Name, "enabled", *req.Enabled)
	w.WriteHeader(http.StatusNoContent)
}

// restartSwitch restarts a switch, which also looks for a firmware update.
func (c *Console) restartSwitch(w http.ResponseWriter, r *http.Request) {
	if c.Speakers == nil {
		http.NotFound(w, r)
		return
	}
	serial := r.PathValue("serial")
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	addr, ok := c.switchAt(ctx, w, serial)
	if !ok {
		return
	}
	if err := c.Speakers.Client.Restart(ctx, addr); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	c.Log.Info("speaker switch restarted from the console", "serial", serial)
	w.WriteHeader(http.StatusNoContent)
}
