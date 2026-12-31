package ssh

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

var _ usecase.ContainerUsageReader = (*Client)(nil)

// usageScript prints the server's uptime and, for every running container a
// deployment owns, its CPU time and memory as read from the kernel's cgroup
// files, the same numbers docker stats uses. Reading the files directly is
// instant, where docker stats takes a second or two per call. It works on
// cgroup v2 (current distributions) and falls back to v1. It runs as the berth
// user, a member of the docker group, with no sudo: the cgroup and
// /proc/<pid>/cgroup files are readable by everyone.
//
// Output, one line each:
//
//	now <seconds since boot>
//	c <id>|<deployment>|<service>|<name>|<cpu µs>|<memory>|<inactive file>|<limit>
var usageScript = usageRead("mountabo.deployment")

// usageRead is usageScript for the containers whose labels match label: a key
// for every deployment, key=value for one.
func usageRead(label string) string {
	return `echo "now $(cut -d' ' -f1 /proc/uptime)"
ids=$(docker ps -q --filter ` + shellQuote("label="+label) + ` 2>/dev/null)
[ -z "$ids" ] ||
docker inspect --format '{{.Id}}|{{.State.Pid}}|{{index .Config.Labels "mountabo.deployment"}}|{{index .Config.Labels "com.docker.compose.service"}}|{{.Name}}' $ids 2>/dev/null |
while IFS='|' read -r id pid dep svc name; do
  [ "$pid" -gt 0 ] 2>/dev/null || continue
  cpu= mem= inact= lim=
  v2=$(sed -n 's/^0:://p' "/proc/$pid/cgroup" 2>/dev/null)
  d="/sys/fs/cgroup$v2"
  if [ -n "$v2" ] && [ -r "$d/cpu.stat" ]; then
    cpu=$(awk '$1=="usage_usec"{print $2}' "$d/cpu.stat" 2>/dev/null)
    mem=$(cat "$d/memory.current" 2>/dev/null)
    inact=$(awk '$1=="inactive_file"{print $2}' "$d/memory.stat" 2>/dev/null)
    lim=$(cat "$d/memory.max" 2>/dev/null)
  else
    c=$(awk -F: '$2 ~ /(^|,)cpuacct(,|$)/{print $3}' "/proc/$pid/cgroup" 2>/dev/null)
    m=$(awk -F: '$2=="memory"{print $3}' "/proc/$pid/cgroup" 2>/dev/null)
    for base in /sys/fs/cgroup/cpuacct /sys/fs/cgroup/cpu,cpuacct; do
      if [ -r "$base$c/cpuacct.usage" ]; then
        cpu=$(awk '{printf "%.0f", $1/1000}' "$base$c/cpuacct.usage" 2>/dev/null)
        break
      fi
    done
    mem=$(cat "/sys/fs/cgroup/memory$m/memory.usage_in_bytes" 2>/dev/null)
    inact=$(awk '$1=="total_inactive_file"{print $2}' "/sys/fs/cgroup/memory$m/memory.stat" 2>/dev/null)
    lim=$(cat "/sys/fs/cgroup/memory$m/memory.limit_in_bytes" 2>/dev/null)
  fi
  [ -n "$cpu" ] || continue
  echo "c $id|$dep|$svc|$name|$cpu|$mem|$inact|$lim"
done
`
}

// usageWatch reads one deployment's containers about every second, ending each
// reading with a line holding only "end". It stops when the connection closes.
func usageWatch(deploymentID string) string {
	return "while :; do\n" + usageRead("mountabo.deployment="+deploymentID) + "echo end\nsleep 1\ndone\n"
}

// shellQuote wraps s in single quotes for bash, so nothing in it is expanded.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// ContainerUsage connects as the target user and reads the usage counters of
// every container a deployment owns.
func (c *Client) ContainerUsage(ctx context.Context, t usecase.SSHTarget) (usecase.UsageReading, error) {
	out, err := c.runOutput(ctx, t, usageScript)
	if err != nil {
		return usecase.UsageReading{}, fmt.Errorf("read container usage: %w", err)
	}
	r, ok := parseUsage(out)
	if !ok {
		return usecase.UsageReading{}, fmt.Errorf("read container usage: no uptime in output")
	}
	return r, nil
}

// WatchUsage reads one deployment's container counters about every second over
// one SSH session, calling each with every reading, until ctx ends or the
// connection fails.
func (c *Client) WatchUsage(ctx context.Context, t usecase.SSHTarget, deploymentID string, each func(usecase.UsageReading)) error {
	client, _, err := c.dial(ctx, t)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	session, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("new session: %w", err)
	}
	defer func() { _ = session.Close() }()
	stdout, err := session.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout: %w", err)
	}
	if err := session.Start(usageWatch(deploymentID)); err != nil {
		return fmt.Errorf("start usage watch: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = session.Close(); _ = client.Close() })
	defer stop()

	err = scanReadings(stdout, each)
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read usage watch: %w", err)
	}
	return fmt.Errorf("usage watch ended")
}

// scanReadings splits usageWatch output into readings at each "end" line.
func scanReadings(r io.Reader, each func(usecase.UsageReading)) error {
	sc := bufio.NewScanner(r)
	var block strings.Builder
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) != "end" {
			block.WriteString(line)
			block.WriteByte('\n')
			continue
		}
		if reading, ok := parseUsage(block.String()); ok {
			each(reading)
		}
		block.Reset()
	}
	return sc.Err()
}

// noLimit is the smallest value treated as "no memory limit". cgroup v1 reports
// an unlimited container as a number near the int64 maximum.
const noLimit = 1 << 62

// parseUsage reads usageScript's output. It reports false when the uptime line
// is missing, since intervals can't be measured without it. Lines it doesn't
// understand are skipped.
func parseUsage(out string) (usecase.UsageReading, bool) {
	var r usecase.UsageReading
	found := false
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "now "); ok {
			up, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err == nil && up > 0 {
				r.Uptime, found = up, true
			}
			continue
		}
		v, ok := strings.CutPrefix(line, "c ")
		if !ok {
			continue
		}
		f := strings.Split(v, "|")
		if len(f) != 8 || f[0] == "" || f[1] == "" {
			continue
		}
		cpu, err := strconv.ParseUint(f[4], 10, 64)
		if err != nil {
			continue
		}
		service := f[2]
		if service == "" || service == "<no value>" { // docker inspect's text for a missing label
			service = strings.TrimPrefix(f[3], "/")
		}
		mem := parseUint(f[5])
		if inact := parseUint(f[6]); inact < mem {
			mem -= inact
		}
		limit := parseUint(f[7]) // "max" on cgroup v2 parses as 0
		if limit >= noLimit {
			limit = 0
		}
		r.Containers = append(r.Containers, usecase.ContainerReading{
			ID: f[0], DeploymentID: f[1], Service: service,
			CPUMicros: cpu, MemBytes: mem, MemLimit: limit,
		})
	}
	return r, found
}

func parseUint(s string) uint64 {
	n, _ := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	return n
}
