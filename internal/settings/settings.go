// Package settings keeps what is set on the console, in settings.json in
// the data directory. Flags and environment variables, when given, win over
// it and lock the setting on the console.
package settings

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"sync"
)

// Settings are the console-editable parts of the configuration.
type Settings struct {
	// Name is what the app calls this home.
	Name string `json:"name,omitempty"`
	// Public is where the app reaches the launchpad from outside the home:
	// host[:port] of a static IP or dynamic DNS name.
	Public []string `json:"public"`
	// Servers are description URLs of media servers discovery misses.
	Servers []string `json:"servers"`
	// Satellite is the minstrel-satellite link, with its invitation code
	// until the satellite has taken it.
	Satellite string `json:"satellite,omitempty"`
	// Subsonic are Subsonic-API servers (Navidrome and the like) the
	// launchpad presents as UPnP media servers, one per account.
	Subsonic []SubsonicServer `json:"subsonic,omitempty"`
	// BridgePort is where the Subsonic bridge listens; 0 for the default.
	BridgePort int `json:"bridgePort,omitempty"`
	// SpeakerSwitches say which player feeds each Audioflow switch, so the
	// app can offer its rooms with that player.
	SpeakerSwitches []SpeakerSwitch `json:"speakerSwitches,omitempty"`
}

// SpeakerSwitch links a speaker switch, by serial number, to the player
// wired to its input.
type SpeakerSwitch struct {
	Serial string `json:"serial"`
	// Player is the player's UPnP UDN; PlayerName is kept for the console
	// while the player is off.
	Player     string `json:"player"`
	PlayerName string `json:"playerName,omitempty"`
}

// SubsonicServer is one Subsonic-API server and the accounts used on it.
type SubsonicServer struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// URL is the server's base address, e.g. http://192.168.1.5:4533.
	URL      string            `json:"url"`
	Accounts []SubsonicAccount `json:"accounts"`
}

// Access is how far from home every paired device may use an account,
// beyond the devices given it one by one.
type Access string

const (
	// AccessNone: only devices given the account on the console.
	AccessNone Access = ""
	// AccessLAN: also every paired device while it is at home.
	AccessLAN Access = "lan"
	// AccessRemote: also every paired device, anywhere.
	AccessRemote Access = "remote"
)

// Valid keeps a typo from quietly meaning "nobody".
func (a Access) Valid() bool { return a == AccessNone || a == AccessLAN || a == AccessRemote }

// SubsonicAccount is one login on a Subsonic server. Each is its own UPnP
// server in the app, so one Navidrome with two users is two servers.
type SubsonicAccount struct {
	ID string `json:"id"`
	// Name is what the app shows; empty for "<server> (<user>)".
	Name     string `json:"name,omitempty"`
	User     string `json:"user"`
	Password string `json:"password"`
	// LegacyAuth sends the password instead of a salted token.
	LegacyAuth bool `json:"legacyAuth,omitempty"`
	// Default is who may use it without being given it (see Access).
	Default Access `json:"default,omitempty"`
	// ReadOnly refuses playlist changes whoever asks.
	ReadOnly bool `json:"readOnly,omitempty"`
	// Announce serves the account to the whole home network as a plain
	// DLNA server. Only for read-only accounts.
	Announce bool `json:"announce,omitempty"`
}

// EffectiveDefault is Default, raised to at least LAN for an announced
// account: anything at home can browse it anyway, so paired devices there
// see it too.
func (a SubsonicAccount) EffectiveDefault() Access {
	if a.Announce && a.ReadOnly && a.Default == AccessNone {
		return AccessLAN
	}
	return a.Default
}

// File is a settings file.
type File struct {
	path string
	mu   sync.Mutex
}

func Open(path string) *File { return &File{path: path} }

// Load reads the settings; a missing file gives empty settings.
func (f *File) Load() (Settings, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var s Settings
	data, err := os.ReadFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(data, &s)
}

func (f *File) Save(s Settings) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := f.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, f.path)
}
