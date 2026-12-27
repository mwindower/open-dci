package bmp

import (
	"bytes"
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"reflect"
	"testing"
	"time"
)

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func u16(n int) []byte { return binary.BigEndian.AppendUint16(nil, uint16(n)) }

func message(typ byte, body []byte) []byte {
	return cat([]byte{3}, binary.BigEndian.AppendUint32(nil, uint32(headerLen+len(body))), []byte{typ}, body)
}

// perPeer: type, flags, distinguisher, address, AS, BGP ID, timestamp.
func perPeer(typ, flags byte) []byte {
	h := make([]byte, perPeerLen)
	h[0], h[1] = typ, flags
	if typ != peerLocRIB {
		h[10], h[11], h[25] = 0xfe, 0x80, 1 // fe80::1
	}
	binary.BigEndian.PutUint32(h[26:], 4200000014)
	return h
}

// update is a BGP UPDATE with one MP_REACH or MP_UNREACH attribute.
func update(announce bool, afi int, safi byte, nlri []byte) []byte {
	v, typ := cat(u16(afi), []byte{safi}, nlri), byte(15)
	if announce {
		v, typ = cat(u16(afi), []byte{safi, 4, 1, 1, 1, 1, 0}, nlri), 14
	}
	attr := cat([]byte{0x90, typ}, u16(len(v)), v)
	body := cat(u16(0), u16(len(attr)), attr)
	return cat(bytes.Repeat([]byte{0xff}, 16), u16(19+len(body)), []byte{2}, body)
}

var (
	rdBytes = []byte{0, 1, 10, 0, 0, 16, 0x0f, 0x8d} // 10.0.0.16:3981
	vpnNLRI = cat([]byte{88 + 24, 0, 0, 1}, rdBytes, []byte{10, 0, 16})
	type5   = cat([]byte{5, 34}, rdBytes, make([]byte, 14), []byte{24, 10, 0, 16, 0}, make([]byte, 7))
	type3   = cat([]byte{3, 2, 0, 0})
)

func TestParseUpdate(t *testing.T) {
	for _, c := range []struct {
		name string
		msg  []byte
		want []change
	}{
		{"vpn", update(true, 1, 128, vpnNLRI), []change{{"ipv4-vpn", true, []string{"10.0.0.16:3981 10.0.16.0/24"}}}},
		{"vpn withdrawn", update(false, 1, 128, vpnNLRI), []change{{"ipv4-vpn", false, []string{"10.0.0.16:3981 10.0.16.0/24"}}}},
		{"evpn, type-3 ignored", update(true, 25, 70, cat(type3, type5)), []change{{"evpn", true, []string{"10.0.0.16:3981 10.0.16.0/24"}}}},
		{"ipv6", update(true, 2, 1, []byte{32, 0x20, 0x01, 0x0d, 0xb8}), []change{{"ipv6-unicast", true, []string{"2001:db8::/32"}}}},
		{"end of RIB", update(false, 1, 128, nil), nil},
	} {
		got, err := parseUpdate(c.msg)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, %v; want %v", c.name, got, err, c.want)
		}
		// truncated anywhere: an error or nothing, never a panic
		for i := range c.msg {
			_, _ = parseUpdate(c.msg[:i])
		}
	}
}

func TestStation(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	st := &Station{Log: slog.New(slog.DiscardHandler)}
	go st.Serve(l)
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	send := func(typ byte, parts ...[]byte) { _, _ = io.Copy(c, bytes.NewReader(message(typ, cat(parts...)))) }
	expect := func(what string, want map[string][]Peer) {
		t.Helper()
		var got map[string][]Peer
		for range 200 {
			if got = st.State(); reflect.DeepEqual(got, want) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Errorf("%s: %+v, want %+v", what, got, want)
	}
	route := func(s ...string) map[string][]string {
		return map[string][]string{"ipv4-vpn": append([]string{}, s...)}
	}
	loc := Peer{"::", 4200000014, "loc-rib", route("10.0.0.16:3981 10.0.16.0/24")}

	send(typeInitiation, u16(sysNameTLV), u16(5), []byte("gw-a1"))
	send(typeRouteMonitoring, perPeer(peerLocRIB, 0), update(true, 1, 128, vpnNLRI))
	send(typeRouteMonitoring, perPeer(0, flagIPv6|flagPost), update(true, 1, 128, vpnNLRI))
	expect("announced", map[string][]Peer{"gw-a1": {loc, {"fe80::1", 4200000014, "post-policy", route("10.0.0.16:3981 10.0.16.0/24")}}})
	send(typeRouteMonitoring, perPeer(0, flagIPv6|flagPost), update(false, 1, 128, vpnNLRI))
	expect("withdrawn", map[string][]Peer{"gw-a1": {loc, {"fe80::1", 4200000014, "post-policy", route()}}})
	send(typePeerDown, perPeer(0, flagIPv6), []byte{1})
	expect("peer down", map[string][]Peer{"gw-a1": {loc}})
	c.Close()
	expect("session closed", map[string][]Peer{})
}
