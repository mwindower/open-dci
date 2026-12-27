package bmp

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
)

// Station accepts BMP sessions and keeps what they report. A router's state
// goes with its session.
type Station struct {
	Log *slog.Logger

	mu      sync.Mutex
	routers map[*router]bool
}

type router struct {
	name  string
	peers map[peerKey]*peer
}

type peerKey struct{ addr, rib string }

type peer struct {
	asn uint32
	// routes by family
	routes map[string]map[string]bool
}

// Peer is a BGP peer of a router (address "::" for the Loc-RIB) with the
// routes of one of its RIBs, sorted, by family: ipv4-unicast, ipv6-unicast,
// ipv4-vpn, ipv6-vpn, evpn (type-5).
type Peer struct {
	Address string
	ASN     uint32
	RIB     string // pre-policy, post-policy or loc-rib
	Routes  map[string][]string
}

// Serve accepts sessions until l is closed.
func (s *Station) Serve(l net.Listener) error {
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer c.Close()
			if err := s.session(c); err != nil && !errors.Is(err, io.EOF) {
				s.Log.Error("session", "router", c.RemoteAddr(), "err", err)
			}
		}()
	}
}

func (s *Station) session(c io.Reader) error {
	r := &router{peers: map[peerKey]*peer{}}
	s.mu.Lock()
	if s.routers == nil {
		s.routers = map[*router]bool{}
	}
	s.routers[r] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.routers, r)
		s.mu.Unlock()
	}()
	for {
		typ, body, err := readMessage(c)
		if err != nil {
			return err
		}
		s.mu.Lock()
		err = r.handle(typ, body)
		s.mu.Unlock()
		if err != nil {
			return err
		}
	}
}

func (r *router) handle(typ byte, body []byte) error {
	if typ == typeInitiation {
		r.name = sysName(body)
		return nil
	}
	if typ != typeRouteMonitoring && typ != typePeerUp && typ != typePeerDown {
		return nil
	}
	h, rest, err := parsePeer(body)
	if err != nil {
		return err
	}
	key := peerKey{h.addr.String(), h.rib}
	switch typ {
	case typePeerUp:
		r.peer(key, h.asn)
	case typePeerDown: // it ends the peer's pre- and post-policy routes
		for k := range r.peers {
			if k.addr == key.addr && (k.rib == "loc-rib") == (key.rib == "loc-rib") {
				delete(r.peers, k)
			}
		}
	case typeRouteMonitoring:
		changes, err := parseUpdate(rest)
		if err != nil {
			return err
		}
		p := r.peer(key, h.asn)
		for _, c := range changes {
			if p.routes[c.family] == nil {
				p.routes[c.family] = map[string]bool{}
			}
			for _, route := range c.routes {
				if c.announced {
					p.routes[c.family][route] = true
				} else {
					delete(p.routes[c.family], route)
				}
			}
		}
	}
	return nil
}

func (r *router) peer(k peerKey, asn uint32) *peer {
	if r.peers[k] == nil {
		r.peers[k] = &peer{asn: asn, routes: map[string]map[string]bool{}}
	}
	return r.peers[k]
}

// State returns the peers of every connected router, by its name.
func (s *Station) State() map[string][]Peer {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][]Peer{}
	for r := range s.routers {
		peers := []Peer{}
		for k, p := range r.peers {
			routes := map[string][]string{}
			for family, set := range p.routes {
				list := []string{}
				for route := range set {
					list = append(list, route)
				}
				slices.Sort(list)
				routes[family] = list
			}
			peers = append(peers, Peer{Address: k.addr, ASN: p.asn, RIB: k.rib, Routes: routes})
		}
		slices.SortFunc(peers, func(a, b Peer) int { return strings.Compare(a.Address+a.RIB, b.Address+b.RIB) })
		out[r.name] = peers
	}
	return out
}

// ServeHTTP answers with State as JSON.
func (s *Station) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", " ")
	_ = enc.Encode(s.State())
}
