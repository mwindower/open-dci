package zebra

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

// Vtyctl talks to the local zebra-rs via the vtyctl binary.
type Vtyctl struct {
	Path string // default "vtyctl"
}

func (v Vtyctl) run(stdin string, args ...string) (string, error) {
	bin := v.Path
	if bin == "" {
		bin = "vtyctl"
	}
	cmd := exec.Command(bin, args...)
	var out, errb bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(stdin), &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("vtyctl %s: %w: %s%s", args[0], err, tail(out.String()), tail(errb.String()))
	}
	return out.String(), nil
}

// tail keeps an error message readable.
func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 500 {
		s = "…" + s[len(s)-500:]
	}
	return s
}

// Show runs a single show command.
func (v Vtyctl) Show(cmd string) (string, error) { return v.run("", "show", cmd) }

// ShowJSON runs a show command and decodes its JSON output.
func (v Vtyctl) ShowJSON(cmd string, out any) error {
	s, err := v.run("", "show", "-j", cmd)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(s), out); err != nil {
		return fmt.Errorf("decode %q: %w", cmd, err)
	}
	return nil
}

// Running returns the lines of the running configuration.
func (v Vtyctl) Running() ([]string, error) {
	s, err := v.Show("show running-config formal")
	if err != nil {
		return nil, err
	}
	return Parse(s), nil
}

// Apply commits "set" and "delete" lines on top of the running configuration,
// as one atomic commit: zebra-rs takes all of them or none.
func (v Vtyctl) Apply(lines []string) error {
	if len(lines) == 0 {
		return nil
	}
	for _, l := range lines {
		// anything else makes zebra-rs take the input for a complete
		// configuration that replaces the running one
		if !strings.HasPrefix(l, "set ") && !strings.HasPrefix(l, "delete ") {
			return fmt.Errorf("vtyctl apply: not a set or delete line: %q", l)
		}
	}
	out, err := v.run(strings.Join(lines, "\n")+"\n", "apply", "-f", "/dev/stdin")
	if err != nil {
		return err
	}
	// vtyctl exits 0 when the daemon rejects the commit
	if strings.TrimSpace(out) != "applied" {
		return fmt.Errorf("vtyctl apply: %s", tail(out))
	}
	return nil
}
