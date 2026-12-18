package audioflow

import (
	"context"
	"errors"
	"sync"
)

// Link says which player feeds a switch: Player is the player's UPnP UDN.
type Link struct {
	Serial string
	Player string
}

// Room set is what the app sees: a switch behind a player, and its zones.
type Rooms struct {
	// Player is the UDN of the player wired to the switch.
	Player string `json:"player"`
	Switch
}

// ErrUnknownSwitch: no linked switch with that serial number is on the
// network now.
var ErrUnknownSwitch = errors.New("no such speaker switch")

// Service answers the app: the rooms of every linked switch it can reach.
type Service struct {
	Finder *Finder
	Client *Client
	// Links are read each time, so console changes apply at once.
	Links func() []Link

	// One change at a time per switch: two phones tapping rooms at once
	// would otherwise interleave their on and off commands.
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func (s *Service) lock(serial string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locks == nil {
		s.locks = map[string]*sync.Mutex{}
	}
	l := s.locks[serial]
	if l == nil {
		l = &sync.Mutex{}
		s.locks[serial] = l
	}
	return l
}

// List reads every linked switch that is on the network. One that doesn't
// answer is left out; the app then shows the player without rooms.
func (s *Service) List(ctx context.Context) []Rooms {
	out := []Rooms{}
	for _, l := range s.Links() {
		if l.Player == "" {
			continue
		}
		addr, ok := s.Finder.Addr(l.Serial)
		if !ok {
			continue
		}
		sw, err := s.Client.Get(ctx, addr)
		if err != nil || sw.Serial != l.Serial {
			// Another device may have taken its address; look again.
			s.Finder.Refresh()
			continue
		}
		out = append(out, Rooms{Player: l.Player, Switch: forApp(sw)})
	}
	return out
}

// Set turns on exactly the zones in on, for a linked switch.
func (s *Service) Set(ctx context.Context, serial string, on []int) (Rooms, error) {
	var player string
	for _, l := range s.Links() {
		if l.Serial == serial && l.Player != "" {
			player = l.Player
		}
	}
	addr, ok := s.Finder.Addr(serial)
	if player == "" || !ok {
		return Rooms{}, ErrUnknownSwitch
	}
	l := s.lock(serial)
	l.Lock()
	defer l.Unlock()
	// Make sure the address is still this switch before switching anything.
	if sw, err := s.Client.Get(ctx, addr); err != nil || sw.Serial != serial {
		s.Finder.Refresh()
		return Rooms{}, ErrUnknownSwitch
	}
	sw, err := s.Client.Set(ctx, addr, on)
	return Rooms{Player: player, Switch: forApp(sw)}, err
}

// forApp leaves out what the app has no use for: the rooms that can't be
// chosen, and the name of the home's Wi-Fi.
func forApp(sw Switch) Switch {
	sw.Disabled, sw.Wifi = nil, ""
	return sw
}
