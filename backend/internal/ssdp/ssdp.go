// Package ssdp implements the SSDP/UPnP responder that lets relume-tv present
// itself to the TV as a Gen-2 Hue bridge. It listens on the multicast
// 239.255.255.250:1900, answers M-SEARCH queries immediately and sends
// periodic NOTIFY ssdp:alive broadcasts.
package ssdp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/trick77/ship/kit/logging"

	"github.com/trick77/relume-tv/internal/config"
	"github.com/trick77/relume-tv/internal/netutil"
	"github.com/trick77/relume-tv/internal/upnp"
)

const (
	multicastAddr = "239.255.255.250:1900"
	notifyEvery   = 60 * time.Second
)

// Responder answers SSDP requests for a bridge identity.
type Responder struct {
	id       config.Identity
	advIP    string // advertised IP in the LOCATION header
	httpPort int
	log      *slog.Logger
	// Debug enables logging of all received SSDP datagrams including headers
	// (to analyze whether/how a TV searches via SSDP).
	Debug bool
	// BurstDuration enables a diagnostic burst of SSDP NOTIFY messages after
	// startup. Defaults to disabled.
	BurstDuration time.Duration
	// BurstInterval is the interval used during the diagnostic burst.
	BurstInterval time.Duration
}

// New creates a Responder. advIP is the IP advertised in the LOCATION header
// (the address of relume-tv's HTTP server).
func New(id config.Identity, advIP string, httpPort int, log *slog.Logger) *Responder {
	return &Responder{id: id, advIP: advIP, httpPort: httpPort, log: log}
}

// Run starts the listener and periodic NOTIFYs and blocks until ctx is cancelled.
func (r *Responder) Run(ctx context.Context) error {
	group := &net.UDPAddr{IP: net.ParseIP("239.255.255.250"), Port: 1900}

	// On multi-NIC hosts, listen specifically on the interface that carries the
	// advertised IP — otherwise Go only listens on the system default interface,
	// which is not necessarily on the TV's network.
	iface, err := netutil.InterfaceForIP(r.advIP)
	if err != nil {
		r.log.Warn("interface for advertise IP not found, using default", "advertise_ip", r.advIP, logging.Err(err))
	} else {
		r.log.Info("multicast interface selected", "iface", iface.Name, "advertise_ip", r.advIP)
	}

	conn, err := net.ListenMulticastUDP("udp4", iface, group)
	if err != nil {
		return fmt.Errorf("ssdp multicast listen: %w", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadBuffer(1 << 20)

	go r.notifyLoop(ctx, conn, group)
	if r.BurstDuration > 0 {
		go r.notifyBurst(ctx, conn, group)
	}

	r.log.Info("SSDP responder up", "advertise_ip", r.advIP, "http_port", r.httpPort)

	buf := make([]byte, 2048)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		n, src, err := conn.ReadFromUDP(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			r.log.Warn("SSDP read failed", logging.Err(err))
			continue
		}
		r.handle(conn, src, buf[:n])
	}
}

// logDatagram logs a received SSDP datagram with the headers relevant for
// device detection. This makes it possible to tell whether a TV is searching
// via SSDP (M-SEARCH) or only announcing itself (NOTIFY), and which device it
// is (SERVER/USER-AGENT).
func (r *Responder) logDatagram(src *net.UDPAddr, msg string) {
	firstLine := msg
	if i := strings.IndexByte(firstLine, '\r'); i >= 0 {
		firstLine = firstLine[:i]
	}
	h := parseHeaders(msg)
	r.log.Info("SSDP datagram received",
		netutil.Peer(src.String()),
		"line", firstLine,
		"st", h["ST"],
		"man", h["MAN"],
		"nt", h["NT"],
		"nts", h["NTS"],
		"server", h["SERVER"],
		"user_agent", h["USER-AGENT"],
		"location", h["LOCATION"],
	)
}

// parseHeaders splits an SSDP/HTTP message header into headers (keys uppercase).
func parseHeaders(msg string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(msg, "\r\n") {
		i := strings.IndexByte(line, ':')
		if i <= 0 {
			continue
		}
		key := strings.ToUpper(strings.TrimSpace(line[:i]))
		out[key] = strings.TrimSpace(line[i+1:])
	}
	return out
}

func (r *Responder) serverHeader() string {
	return upnp.ServerHeaderDefault
}

// handle answers M-SEARCH queries; everything else is ignored.
func (r *Responder) handle(conn *net.UDPConn, src *net.UDPAddr, data []byte) {
	msg := string(data)
	if r.Debug {
		r.logDatagram(src, msg)
	}
	if !strings.HasPrefix(msg, "M-SEARCH") {
		return
	}
	h := parseHeaders(msg)
	// Answer only searches that target us (ssdp:all, rootdevice, our uuid, the basic
	// device type). The TV also searches for its own services (MediaServer, DIAL),
	// and a Hue answer to those lands in an unrelated UPnP stack. An immediate reply
	// is important because the TV has a short search window (diyHue #988).
	responses := r.searchResponses(h["ST"])
	if len(responses) == 0 {
		if r.Debug {
			r.log.Info("M-SEARCH ignored (foreign ST)", netutil.Peer(src.String()), "st", h["ST"])
		}
		return
	}
	if r.Debug {
		r.log.Info("M-SEARCH answered", netutil.Peer(src.String()), "st", h["ST"])
	}
	for _, resp := range responses {
		if _, err := conn.WriteToUDP([]byte(resp), src); err != nil {
			r.log.Warn("SSDP response failed", logging.Err(err), netutil.Peer(src.String()))
			return
		}
		if r.Debug {
			h := parseHeaders(resp)
			r.log.Info("SSDP datagram sent",
				netutil.Peer(src.String()),
				"kind", "search-response",
				"st", h["ST"],
				"usn", h["USN"],
				"location", h["LOCATION"],
				"cache_control", h["CACHE-CONTROL"],
			)
		}
	}
}

// searchResponses returns the M-SEARCH 200 OK responses for the search target: all
// variants for ssdp:all, the matching variant for one of ours, nothing otherwise.
func (r *Responder) searchResponses(st string) []string {
	st = strings.TrimSpace(st)
	variants := r.ssdpVariants()
	out := make([]string, 0, len(variants))
	for _, v := range variants {
		if !strings.EqualFold(st, "ssdp:all") && !strings.EqualFold(st, v.st) {
			continue
		}
		out = append(out, "HTTP/1.1 200 OK\r\n"+
			"HOST: 239.255.255.250:1900\r\n"+
			"EXT:\r\n"+
			fmt.Sprintf("CACHE-CONTROL: max-age=%d\r\n", v.maxAge())+
			fmt.Sprintf("LOCATION: %s\r\n", r.location(v))+
			"SERVER: "+r.serverHeader()+"\r\n"+
			"hue-bridgeid: "+r.id.BridgeID()+"\r\n"+
			"ST: "+v.st+"\r\n"+
			"USN: "+v.usn+"\r\n"+
			"\r\n")
	}
	return out
}

type ssdpVariant struct {
	st  string
	nt  string
	usn string
}

func (v ssdpVariant) maxAge() int {
	return 100
}

func (r *Responder) location(ssdpVariant) string {
	return fmt.Sprintf("http://%s:%d/description.xml", r.advIP, r.httpPort)
}

func (r *Responder) ssdpVariants() []ssdpVariant {
	uuid := r.id.UUID()
	return []ssdpVariant{
		{st: "upnp:rootdevice", nt: "upnp:rootdevice", usn: "uuid:" + uuid + "::upnp:rootdevice"},
		{st: "uuid:" + uuid, nt: "uuid:" + uuid, usn: "uuid:" + uuid},
		{
			st:  "urn:schemas-upnp-org:device:basic:1",
			nt:  "urn:schemas-upnp-org:device:basic:1",
			usn: "uuid:" + uuid + "::urn:schemas-upnp-org:device:basic:1",
		},
	}
}

// notifyLoop periodically sends NOTIFY ssdp:alive to the multicast.
func (r *Responder) notifyLoop(ctx context.Context, conn *net.UDPConn, group *net.UDPAddr) {
	t := time.NewTicker(notifyEvery)
	defer t.Stop()
	r.sendNotify(conn, group)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.sendNotify(conn, group)
		}
	}
}

func (r *Responder) notifyBurst(ctx context.Context, conn *net.UDPConn, group *net.UDPAddr) {
	interval := r.BurstInterval
	if interval <= 0 {
		interval = time.Second
	}
	r.log.Info("discovery burst started", "duration", r.BurstDuration, "interval", interval)
	runBurst(ctx, interval, r.BurstDuration, func() {
		r.sendNotify(conn, group)
		if r.Debug {
			r.log.Info("discovery burst notify sent")
		}
	})
	r.log.Info("discovery burst finished")
}

func runBurst(ctx context.Context, interval, duration time.Duration, send func()) {
	if duration <= 0 {
		return
	}
	if interval <= 0 {
		interval = time.Second
	}
	deadline := time.NewTimer(duration)
	defer deadline.Stop()
	t := time.NewTicker(interval)
	defer t.Stop()

	send()
	for {
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-t.C:
			send()
		}
	}
}

func (r *Responder) sendNotify(conn *net.UDPConn, group *net.UDPAddr) {
	for _, msg := range r.notifyMessages() {
		if _, err := conn.WriteToUDP([]byte(msg), group); err != nil {
			r.log.Warn("SSDP notify failed", logging.Err(err))
			return
		}
		if r.Debug {
			h := parseHeaders(msg)
			r.log.Info("SSDP datagram sent",
				"to", group.String(),
				"kind", "notify",
				"nt", h["NT"],
				"usn", h["USN"],
				"location", h["LOCATION"],
				"cache_control", h["CACHE-CONTROL"],
			)
		}
	}
}

func (r *Responder) notifyMessages() []string {
	variants := r.ssdpVariants()
	msgs := make([]string, 0, len(variants))
	for _, v := range variants {
		msg := "NOTIFY * HTTP/1.1\r\n" +
			"HOST: 239.255.255.250:1900\r\n" +
			fmt.Sprintf("CACHE-CONTROL: max-age=%d\r\n", v.maxAge()) +
			fmt.Sprintf("LOCATION: %s\r\n", r.location(v)) +
			"SERVER: " + r.serverHeader() + "\r\n" +
			"NTS: ssdp:alive\r\n" +
			"hue-bridgeid: " + r.id.BridgeID() + "\r\n" +
			"NT: " + v.nt + "\r\n" +
			"USN: " + v.usn + "\r\n" +
			"\r\n"
		msgs = append(msgs, msg)
	}
	return msgs
}
