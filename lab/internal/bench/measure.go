package bench

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"text/tabwriter"
	"time"
)

// Source provides the DUT's Info and Stats: the DUT itself, or a Client.
type Source interface {
	Stats() (*Stats, error)
}

// Client reads them from a remote DUT's Handler.
type Client struct {
	URL  string
	http http.Client
}

// NewClient connects to a DUT at host:port and returns its Info.
func NewClient(addr string) (*Client, *Info, error) {
	c := &Client{URL: "http://" + addr, http: http.Client{Timeout: 5 * time.Second}}
	var i Info
	if err := c.get("/info", &i); err != nil {
		return nil, nil, err
	}
	return c, &i, nil
}

// Stats implements Source.
func (c *Client) Stats() (*Stats, error) {
	var s Stats
	return &s, c.get("/stats", &s)
}

func (c *Client) get(path string, v any) error {
	r, err := c.http.Get(c.URL + path)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return fmt.Errorf("%s%s: %s", c.URL, path, r.Status)
	}
	return json.NewDecoder(r.Body).Decode(v)
}

// Result is one measurement.
type Result struct {
	Traffic
	Mode      Mode    `json:"mode"`
	Kind      string  `json:"kind"`      // "max": offered as much as possible; "no-loss": the highest rate within the loss limit
	Offered   float64 `json:"offered"`   // packets per second
	Forwarded float64 `json:"forwarded"` // leaving the DUT
	Usage
}

// Loss is the share of the offered packets that didn't come out, 0 to 1.
func (r Result) Loss() float64 {
	if r.Offered == 0 {
		return 0
	}
	return max(0, 1-r.Forwarded/r.Offered)
}

// GeneratorLimited reports whether the DUT kept up with the offered rate.
func (r Result) GeneratorLimited() bool { return r.Loss() < 0.005 }

// Bench measures one DUT with one generator.
type Bench struct {
	Gen      *Generator
	DUT      Source
	Info     *Info
	Warmup   time.Duration
	Duration time.Duration
	// DUTCPUs limits the CPU usage to the DUT's CPUs, if the generator runs
	// on the same machine
	DUTCPUs []int
}

// Run offers t at pps (0: as fast as possible) and reports what the DUT forwarded.
func (b *Bench) Run(t Traffic, pps float64) (*Result, error) {
	frames, err := Frames(t, b.Info, b.Gen.MAC())
	if err != nil {
		return nil, err
	}
	stop := b.Gen.Start(frames, pps)
	time.Sleep(b.Warmup)
	t0, sent0 := time.Now(), b.Gen.sent.Load()
	s0, err := b.DUT.Stats()
	if err != nil {
		stop()
		return nil, err
	}
	time.Sleep(b.Duration)
	t1, sent1 := time.Now(), b.Gen.sent.Load()
	s1, err := b.DUT.Stats()
	if serr := stop(); serr != nil {
		return nil, serr
	}
	if err != nil {
		return nil, err
	}
	if len(b.DUTCPUs) > 0 {
		if s := share(s0, s1, b.Gen.cpus); s > 0.05 {
			return nil, fmt.Errorf("the sending CPUs process %.0f %% of the packets: the DUT doesn't run on its own CPUs, the result would be wrong", s*100)
		}
	}
	// each side by its own clock
	return &Result{
		Traffic: t, Mode: b.Info.Mode, Kind: "max",
		Offered:   float64(sent1-sent0) / t1.Sub(t0).Seconds(),
		Forwarded: float64(s1.TxPackets-s0.TxPackets) / s1.Time.Sub(s0.Time).Seconds(),
		Usage:     usage(s0, s1, b.DUTCPUs),
	}, nil
}

// Search finds the highest rate that loses at most maxLoss (like RFC 2544's
// throughput, with a tolerance): max is the Run without a limit.
func (b *Bench) Search(t Traffic, max *Result, maxLoss float64) (*Result, error) {
	r, err := search(max, maxLoss, func(pps float64) (*Result, error) { return b.Run(t, pps) })
	if r != nil {
		r.Kind = "no-loss"
	}
	return r, err
}

const searchPrecision = 0.03 // of the result

func search(top *Result, maxLoss float64, run func(pps float64) (*Result, error)) (*Result, error) {
	if top.Loss() <= maxLoss {
		r := *top
		return &r, nil // the generator is the limit
	}
	lo, hi := 0.0, top.Offered
	best := &Result{Traffic: top.Traffic, Mode: top.Mode}
	if top.Forwarded == 0 {
		return best, nil
	}
	// a DUT forwards at most a little more below saturation than in it
	next := min(hi, top.Forwarded*1.1)
	for hi-lo > searchPrecision*hi {
		r, err := run(next)
		if err != nil {
			return nil, err
		}
		if r.Loss() <= maxLoss {
			best, lo = r, next
		} else {
			hi = next
		}
		next = (lo + hi) / 2
		if hi < 1000 {
			break // nothing gets through
		}
	}
	return best, nil
}

// WriteTable prints results for people.
func WriteTable(w io.Writer, rs []*Result) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "mode\tdirection\tsize\ttenants\tflows\tflow label\trate\toffered Mpps\tforwarded Mpps\tloss\ttenant Gbit/s\tbusy cores\tMpps/core\tCPUs used\thottest CPU")
	for _, r := range rs {
		perCore := "-"
		if r.Busy > 0.05 {
			perCore = fmt.Sprintf("%.3f", r.Forwarded/1e6/r.Busy)
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%v\t%s\t%.3f\t%.3f\t%.1f %%\t%.2f\t%.1f\t%s\t%d\t%.0f %%\n",
			r.Mode, r.Dir, r.Size, r.Tenants, r.Flows, r.FlowLabel, r.Kind, r.Offered/1e6, r.Forwarded/1e6, r.Loss()*100,
			r.Forwarded*float64(r.Size)*8/1e9, r.Busy, perCore, r.Used, r.Hottest*100)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	for _, r := range rs {
		if r.Kind == "max" && r.GeneratorLimited() {
			fmt.Fprintln(w, "\nLines without loss at rate \"max\": the generator was the limit, the DUT can forward more.\nTheir Mpps/core is an extrapolation from a CPU that wasn't busy.")
			break
		}
	}
	return nil
}

// WriteCSV prints results for programs.
func WriteCSV(w io.Writer, rs []*Result) error {
	c := csv.NewWriter(w)
	c.Write([]string{"mode", "direction", "size", "tenants", "flows", "flow_label", "rate", "offered_pps", "forwarded_pps", "loss", "busy_cores", "cpus_used", "hottest_cpu_share"})
	f := func(v float64, prec int) string { return strconv.FormatFloat(v, 'f', prec, 64) }
	for _, r := range rs {
		c.Write([]string{string(r.Mode), string(r.Dir), strconv.Itoa(r.Size), strconv.Itoa(r.Tenants), strconv.Itoa(r.Flows),
			strconv.FormatBool(r.FlowLabel), r.Kind, f(r.Offered, 0), f(r.Forwarded, 0), f(r.Loss(), 4), f(r.Busy, 2), strconv.Itoa(r.Used), f(r.Hottest, 3)})
	}
	c.Flush()
	return c.Error()
}
