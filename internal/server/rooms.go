package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/imush/minstrel-launchpad/internal/audioflow"
	"github.com/imush/minstrel-launchpad/internal/auth"
)

// rooms serves /api/rooms: which rooms a player behind a speaker switch
// plays in, and changing them, for devices given that on the console.
func (h *Handler) rooms(w http.ResponseWriter, r *http.Request, dev auth.Device) {
	if h.Rooms == nil {
		http.NotFound(w, r)
		return
	}
	if !dev.Rooms {
		http.Error(w, "this device may not switch rooms", http.StatusForbidden)
		return
	}
	serial, one := strings.CutPrefix(r.URL.Path, "/api/rooms/")
	switch {
	case !one && r.Method == http.MethodGet:
		writeJSON(w, map[string]any{"switches": h.Rooms.List(r.Context())})
	case one && serial != "" && r.Method == http.MethodPut:
		var req struct {
			On []int `json:"on"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		rooms, err := h.Rooms.Set(r.Context(), serial, req.On)
		switch {
		case errors.Is(err, audioflow.ErrUnknownSwitch):
			http.Error(w, err.Error(), http.StatusNotFound)
		case errors.Is(err, audioflow.ErrSilent), errors.Is(err, audioflow.ErrNoZone):
			http.Error(w, err.Error(), http.StatusBadRequest)
		case err != nil:
			h.Log.Info("speaker switch failed", "serial", serial, "err", err)
			http.Error(w, "the speaker switch didn't answer", http.StatusBadGateway)
		default:
			h.Log.Info("rooms switched", "serial", serial, "on", req.On)
			writeJSON(w, rooms)
		}
	default:
		http.NotFound(w, r)
	}
}
