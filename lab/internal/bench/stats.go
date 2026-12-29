package bench

import (
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Stats is a snapshot of the DUT's counters.
type Stats struct {
	Time      time.Time `json:"time"`
	RxPackets uint64    `json:"rxPackets"` // of the uplink
	TxPackets uint64    `json:"txPackets"`
	RxDropped uint64    `json:"rxDropped"` // incl. the NIC's own drops, where the driver reports them
	CPUs      []CPU     `json:"cpus"`
}

// CPU holds one CPU's counters.
type CPU struct {
	ID      int    `json:"id"`
	Busy    uint64 `json:"busy"` // clock ticks, everything but idle and iowait
	Total   uint64 `json:"total"`
	Packets uint64 `json:"packets"` // passes through the kernel's receive path (several per packet)
}

// Stats reads the DUT's counters.
func (d *DUT) Stats() (*Stats, error) {
	l, err := d.h.LinkByName(d.dev)
	if err != nil {
		return nil, err
	}
	s := &Stats{Time: time.Now()}
	if c := l.Attrs().Statistics; c != nil {
		s.RxPackets, s.TxPackets, s.RxDropped = c.RxPackets, c.TxPackets, c.RxDropped+c.RxMissedErrors
		if l.Type() == "veth" {
			// what a veth drops on sending didn't fit into its peer's short
			// ring: the DUT forwarded it, the generator's side was too slow
			s.TxPackets += c.TxDropped
		}
	}
	stat, err := os.ReadFile("/proc/stat")
	if err != nil {
		return nil, err
	}
	soft, err := os.ReadFile("/proc/net/softnet_stat")
	if err != nil {
		return nil, err
	}
	s.CPUs, err = parseCPUs(string(stat), string(soft))
	return s, err
}

// parseCPUs joins /proc/stat and /proc/net/softnet_stat.
func parseCPUs(stat, softnet string) ([]CPU, error) {
	packets := map[int]uint64{}
	for i, l := range strings.Split(strings.TrimSpace(softnet), "\n") {
		f := strings.Fields(l)
		if len(f) == 0 {
			continue
		}
		n, err := strconv.ParseUint(f[0], 16, 64)
		if err != nil {
			return nil, fmt.Errorf("softnet_stat: %w", err)
		}
		id := i // column 13 is the CPU, which matters if some are offline
		if len(f) > 12 {
			if c, err := strconv.ParseInt(f[12], 16, 32); err == nil {
				id = int(c)
			}
		}
		packets[id] = n
	}
	var out []CPU
	for l := range strings.Lines(stat) {
		f := strings.Fields(l)
		if len(f) < 9 || !strings.HasPrefix(f[0], "cpu") || f[0] == "cpu" {
			continue
		}
		id, err := strconv.Atoi(f[0][3:])
		if err != nil {
			return nil, fmt.Errorf("stat: %w", err)
		}
		c := CPU{ID: id, Packets: packets[id]}
		// user nice system idle iowait irq softirq steal
		for i, v := range f[1:9] {
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("stat: %w", err)
			}
			c.Total += n
			if i != 3 && i != 4 {
				c.Busy += n
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// Handler serves the DUT's Info and Stats to the generator.
func (d *DUT) Handler() http.Handler {
	m := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any, err error) {
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	m.HandleFunc("GET /info", func(w http.ResponseWriter, _ *http.Request) { reply(w, d.Info, nil) })
	m.HandleFunc("GET /stats", func(w http.ResponseWriter, _ *http.Request) {
		s, err := d.Stats()
		reply(w, s, err)
	})
	return m
}

// Usage is what the DUT's CPUs did between two snapshots.
type Usage struct {
	Busy    float64 `json:"busy"`    // busy CPUs, 1.0 = one core completely
	Used    int     `json:"used"`    // CPUs with at least 5 % of the busiest one's packets
	Hottest float64 `json:"hottest"` // the busiest CPU's share of the packets, 0 to 1
}

// usage compares two snapshots; only (if not empty) limits it to these CPUs.
func usage(a, b *Stats, only []int) Usage {
	var u Usage
	before, want := map[int]CPU{}, map[int]bool{}
	for _, c := range a.CPUs {
		before[c.ID] = c
	}
	for _, id := range only {
		want[id] = true
	}
	var packets []uint64
	var sum uint64
	for _, c := range b.CPUs {
		o, ok := before[c.ID]
		if !ok || len(only) > 0 && !want[c.ID] {
			continue
		}
		if t := c.Total - o.Total; t > 0 {
			u.Busy += float64(c.Busy-o.Busy) / float64(t)
		}
		packets = append(packets, c.Packets-o.Packets)
		sum += c.Packets - o.Packets
	}
	if sum == 0 {
		return u
	}
	sort.Slice(packets, func(i, j int) bool { return packets[i] > packets[j] })
	u.Hottest = float64(packets[0]) / float64(sum)
	for _, p := range packets {
		if p*20 >= packets[0] {
			u.Used++
		}
	}
	return u
}

// share is the part of all received packets that these CPUs processed.
func share(a, b *Stats, cpus []int) float64 {
	before, want := map[int]uint64{}, map[int]bool{}
	for _, c := range a.CPUs {
		before[c.ID] = c.Packets
	}
	for _, id := range cpus {
		want[id] = true
	}
	var part, sum float64
	for _, c := range b.CPUs {
		n := float64(c.Packets - before[c.ID])
		sum += n
		if want[c.ID] {
			part += n
		}
	}
	if sum == 0 {
		return 0
	}
	return part / sum
}

// ParseCPUs parses a CPU list like "2,4-7".
func ParseCPUs(s string) ([]int, error) {
	var out []int
	if s == "" {
		return nil, nil
	}
	for _, p := range strings.Split(s, ",") {
		from, to, isRange := strings.Cut(p, "-")
		if !isRange {
			to = from
		}
		a, err1 := strconv.Atoi(from)
		b, err2 := strconv.Atoi(to)
		if err1 != nil || err2 != nil || a < 0 || b < a || b > 8191 {
			return nil, fmt.Errorf("CPU list %q: want e.g. 2,4-7", s)
		}
		for i := a; i <= b; i++ {
			out = append(out, i)
		}
	}
	return out, nil
}

// cpuMask formats CPUs as the kernel's bitmaps: 32-bit hex words, highest first.
func cpuMask(cpus []int) string {
	m := new(big.Int)
	for _, c := range cpus {
		m.SetBit(m, c, 1)
	}
	hex := m.Text(16)
	for i := len(hex) - 8; i > 0; i -= 8 {
		hex = hex[:i] + "," + hex[i:]
	}
	return hex
}
