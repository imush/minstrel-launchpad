package bridge

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/ipv4"

	"github.com/imush/minstrel-launchpad/internal/lan"
)

// SSDP announces the accounts the owner chose to open to the home network,
// so DLNA apps and players find them like any media server: NOTIFY when
// one appears, goes or is due again, and answers to M-SEARCH.
//
// Only read-only accounts are ever announced (see Bridge.Servers); the
// rest are reached through the launchpad alone and never show up here.

const (
	ssdpAddr = "239.255.255.250:1900"
	maxAge   = 1800 // seconds; announcements are repeated well within it
	renewal  = 10 * time.Minute
)

var ssdpGroup = &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 1900}

// announced is what one account says about itself on the network.
type announced struct {
	udn, path string // path of the description, e.g. /d/a1/description.xml
}

// notificationTypes are the NT/ST values a MediaServer:1 answers to, each
// with the USN that goes with it.
func (a announced) types() [][2]string {
	return [][2]string{
		{"upnp:rootdevice", a.udn + "::upnp:rootdevice"},
		{a.udn, a.udn},
		{"urn:schemas-upnp-org:device:MediaServer:1", a.udn + "::urn:schemas-upnp-org:device:MediaServer:1"},
		{cdsType, a.udn + "::" + cdsType},
		{cmsType, a.udn + "::" + cmsType},
	}
}

// RunSSDP announces until ctx ends, then says goodbye. It follows changes
// made with Set: newly announced accounts are announced at once, and ones
// no longer announced say goodbye.
func (b *Bridge) RunSSDP(ctx context.Context) {
	var mu sync.Mutex
	var current []announced
	// The port can change on the console while this runs; every message
	// names the current one.
	port := func() string {
		_, p, _ := net.SplitHostPort(b.Origin())
		return p
	}

	conns := b.listenSSDP(ctx, port)
	defer func() {
		mu.Lock()
		list := current
		mu.Unlock()
		for _, c := range conns {
			c.notify(list, "ssdp:byebye")
			_ = c.conn.Close()
		}
	}()
	for _, c := range conns {
		go c.serve(ctx, func() []announced {
			mu.Lock()
			defer mu.Unlock()
			return current
		}, b.Log.Debug)
	}

	tick := time.NewTicker(renewal)
	defer tick.Stop()
	lastPort := port()
	for {
		next := b.announcedNow()
		mu.Lock()
		gone, added := diff(current, next)
		current = next
		mu.Unlock()
		if p := port(); p != lastPort {
			// Moved: everything is announced again at its new location.
			lastPort, added = p, next
		}
		for _, c := range conns {
			c.notify(gone, "ssdp:byebye")
			// Twice, as UDP may drop one; the spec suggests it.
			c.notify(added, "ssdp:alive")
			c.notify(added, "ssdp:alive")
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			for _, c := range conns {
				c.notify(next, "ssdp:alive")
			}
		case <-b.changed:
		}
	}
}

func (b *Bridge) announcedNow() []announced {
	var out []announced
	for _, s := range b.Servers() {
		if s.Announce {
			out = append(out, announced{udn: s.UDN, path: "/d/" + s.Account + "/description.xml"})
		}
	}
	return out
}

func diff(old, now []announced) (gone, added []announced) {
	has := func(list []announced, a announced) bool {
		for _, x := range list {
			if x == a {
				return true
			}
		}
		return false
	}
	for _, a := range old {
		if !has(now, a) {
			gone = append(gone, a)
		}
	}
	for _, a := range now {
		if !has(old, a) {
			added = append(added, a)
		}
	}
	return gone, added
}

// ssdpConn is the multicast socket on one home-network interface.
type ssdpConn struct {
	ifc  lan.Interface
	conn net.PacketConn
	pc   *ipv4.PacketConn
	log  func(string, ...any)
	port func() string
}

func (b *Bridge) listenSSDP(ctx context.Context, port func() string) []*ssdpConn {
	var out []*ssdpConn
	for _, ifc := range lan.IPv4() {
		lc := net.ListenConfig{Control: reuseAddr}
		// Bound to the group's port on all addresses: other UPnP software on
		// the same host shares it, which is what SO_REUSEPORT is for.
		c, err := lc.ListenPacket(ctx, "udp4", "0.0.0.0:1900")
		if err != nil {
			b.Log.Warn("subsonic bridge: can't listen for SSDP; announced accounts won't be found", "interface", ifc.Name, "err", err)
			continue
		}
		pc := ipv4.NewPacketConn(c)
		if err := pc.JoinGroup(&ifc.Interface, ssdpGroup); err != nil {
			b.Log.Warn("subsonic bridge: can't join SSDP group", "interface", ifc.Name, "err", err)
			_ = c.Close()
			continue
		}
		_ = pc.SetMulticastInterface(&ifc.Interface)
		_ = pc.SetMulticastTTL(2)
		_ = pc.SetControlMessage(ipv4.FlagDst|ipv4.FlagInterface, true)
		out = append(out, &ssdpConn{ifc: ifc, conn: c, pc: pc, log: b.Log.Debug, port: port})
	}
	return out
}

func (c *ssdpConn) location(a announced) string {
	return "http://" + net.JoinHostPort(c.ifc.Addr.String(), c.port()) + a.path
}

const serverHeader = "minstrel-launchpad/1 UPnP/1.0 subsonic-bridge/1"

func (c *ssdpConn) notify(list []announced, nts string) {
	for _, a := range list {
		for _, t := range a.types() {
			var m strings.Builder
			m.WriteString("NOTIFY * HTTP/1.1\r\nHOST: " + ssdpAddr + "\r\n")
			m.WriteString("NT: " + t[0] + "\r\nNTS: " + nts + "\r\nUSN: " + t[1] + "\r\n")
			if nts == "ssdp:alive" {
				m.WriteString("CACHE-CONTROL: max-age=" + strconv.Itoa(maxAge) + "\r\n")
				m.WriteString("LOCATION: " + c.location(a) + "\r\nSERVER: " + serverHeader + "\r\n")
			}
			m.WriteString("\r\n")
			if _, err := c.pc.WriteTo([]byte(m.String()), nil, ssdpGroup); err != nil {
				c.log("ssdp notify failed", "interface", c.ifc.Name, "err", err)
				return
			}
		}
	}
}

// serve answers M-SEARCH requests that arrive on this interface.
func (c *ssdpConn) serve(ctx context.Context, list func() []announced, debug func(string, ...any)) {
	buf := make([]byte, 4096)
	for ctx.Err() == nil {
		n, cm, from, err := c.pc.ReadFrom(buf)
		if err != nil {
			return
		}
		// The socket is bound to all addresses; answer only what came in
		// on this interface, so each answer names an address the asker
		// can reach.
		if cm != nil && cm.IfIndex != 0 && cm.IfIndex != c.ifc.Index {
			continue
		}
		req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(buf[:n])))
		if err != nil || req.Method != "M-SEARCH" || !strings.Contains(req.Header.Get("MAN"), "ssdp:discover") {
			continue
		}
		st := strings.TrimSpace(req.Header.Get("ST"))
		mx, _ := strconv.Atoi(req.Header.Get("MX"))
		var replies [][]byte
		for _, a := range list() {
			for _, t := range a.types() {
				if st != "ssdp:all" && st != t[0] {
					continue
				}
				replies = append(replies, []byte(fmt.Sprintf("HTTP/1.1 200 OK\r\n"+
					"CACHE-CONTROL: max-age=%d\r\nDATE: %s\r\nEXT:\r\nLOCATION: %s\r\nSERVER: %s\r\nST: %s\r\nUSN: %s\r\n\r\n",
					maxAge, time.Now().UTC().Format(http.TimeFormat), c.location(a), serverHeader, t[0], t[1])))
			}
		}
		if len(replies) == 0 {
			continue
		}
		// Spread answers over MX seconds (capped), as the spec asks, so a
		// network full of devices doesn't answer in one burst.
		delay := time.Duration(0)
		if mx > 0 {
			delay = time.Duration(rand.Int64N(int64(min(mx, 3)) * int64(time.Second)))
		}
		go func(to net.Addr) {
			time.Sleep(delay)
			for _, r := range replies {
				if _, err := c.conn.WriteTo(r, to); err != nil {
					debug("ssdp reply failed", "to", to.String(), "err", err)
					return
				}
			}
		}(from)
	}
}
