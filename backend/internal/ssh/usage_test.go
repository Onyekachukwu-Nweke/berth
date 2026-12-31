package ssh

import (
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

func TestParseUsage(t *testing.T) {
	out := strings.Join([]string{
		"now 12345.67",
		// compose service, cgroup v2, limited to 512 MiB: 120 MiB minus 20 MiB cache.
		"c aaa|shop-prod|web|/shop-prod-web-1|1500000|125829120|20971520|536870912",
		// docker run deployment (no service label), v2 "max" = no limit.
		"c bbb|blog-prod|<no value>|/blog-prod|42|1000|0|max",
		// cgroup v1 unlimited.
		"c ccc|api-dev|api|/api-dev-api-1|7|2000|500|9223372036854771712",
		// junk is skipped.
		"warning: something on stderr",
		"c ddd|x|y|z|not-a-number|1|0|0",
		"c eee||svc|/n|1|1|0|0",
		"c fff|short",
	}, "\n")

	r, ok := parseUsage(out)
	if !ok || r.Uptime != 12345.67 {
		t.Fatalf("uptime = %v, %v", r.Uptime, ok)
	}
	if len(r.Containers) != 3 {
		t.Fatalf("got %d containers: %+v", len(r.Containers), r.Containers)
	}
	web, blog, api := r.Containers[0], r.Containers[1], r.Containers[2]
	if web.ID != "aaa" || web.DeploymentID != "shop-prod" || web.Service != "web" || web.CPUMicros != 1_500_000 || web.MemBytes != 100<<20 || web.MemLimit != 512<<20 {
		t.Errorf("web = %+v", web)
	}
	if blog.Service != "blog-prod" || blog.MemLimit != 0 || blog.MemBytes != 1000 {
		t.Errorf("blog = %+v", blog)
	}
	if api.MemLimit != 0 || api.MemBytes != 1500 {
		t.Errorf("api = %+v", api)
	}

	if _, ok := parseUsage("c aaa|d|s|/n|1|1|0|0\n"); ok {
		t.Error("output without uptime was accepted")
	}
}

// Runs the real script against containers on this machine's Docker: a busy,
// memory-limited container a deployment owns is measured, and a container no
// deployment owns is left out.
func TestUsageScript_ReadsRealContainers(t *testing.T) {
	if testing.Short() {
		t.Skip("uses docker")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	if err := exec.Command("docker", "image", "inspect", "alpine:latest").Run(); err != nil {
		t.Skip("docker or alpine:latest not available")
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	dep := "berth-usage-test-" + time.Now().Format("150405.000")
	dep = strings.ReplaceAll(dep, ".", "")
	busy := run("run", "-d", "--rm", "--cpus", "0.5", "--memory", "64m",
		"--label", "mountabo.deployment="+dep, "--label", "com.docker.compose.service=worker",
		"alpine:latest", "sh", "-c", "while :; do :; done")
	other := run("run", "-d", "--rm", "--label", "berth-usage-test=1", "alpine:latest", "sleep", "60")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", busy, other).Run() })

	read := func() (float64, uint64, uint64, uint64) {
		t.Helper()
		out, err := exec.Command("bash", "-c", usageScript).CombinedOutput()
		if err != nil {
			t.Fatalf("script: %v\n%s", err, out)
		}
		r, ok := parseUsage(string(out))
		if !ok {
			t.Fatalf("no uptime in:\n%s", out)
		}
		var found bool
		var cpu, mem, limit uint64
		for _, c := range r.Containers {
			if strings.HasPrefix(other, c.ID[:12]) {
				t.Errorf("read a container no deployment owns: %+v", c)
			}
			if c.DeploymentID == dep {
				if c.Service != "worker" || !strings.HasPrefix(c.ID, busy[:12]) {
					t.Errorf("busy container = %+v", c)
				}
				found, cpu, mem, limit = true, c.CPUMicros, c.MemBytes, c.MemLimit
			}
		}
		if !found {
			t.Fatalf("busy container not read:\n%s", out)
		}
		return r.Uptime, cpu, mem, limit
	}

	up1, cpu1, _, _ := read()
	time.Sleep(2 * time.Second)
	up2, cpu2, mem, limit := read()

	cores := float64(cpu2-cpu1) / 1e6 / (up2 - up1)
	if cores < 0.3 || cores > 0.6 {
		t.Errorf("busy container used %.2f cores, want about 0.5", cores)
	}
	if limit != 64<<20 {
		t.Errorf("limit = %d, want 64 MiB", limit)
	}
	if mem == 0 || mem > 64<<20 {
		t.Errorf("memory = %d", mem)
	}
}

func TestScanReadings_SplitsAtEnd(t *testing.T) {
	out := "now 10.5\nc a|d|web|/w|1|2|0|0\nend\nnow 11.5\nend\ngarbage\nend\nnow 12.5\nc a|d|web|/w|9|2|0|0\n"
	var got []float64
	if err := scanReadings(strings.NewReader(out), func(r usecase.UsageReading) { got = append(got, r.Uptime) }); err != nil {
		t.Fatal(err)
	}
	// "garbage" has no uptime and is dropped; the last block never ended.
	if len(got) != 2 || got[0] != 10.5 || got[1] != 11.5 {
		t.Errorf("readings = %v", got)
	}
}

func TestUsageWatch_QuotesTheDeployment(t *testing.T) {
	s := usageWatch("x'; touch /tmp/pwned; '")
	if !strings.Contains(s, `'label=mountabo.deployment=x'\''; touch /tmp/pwned; '\'''`) {
		t.Errorf("deployment id not quoted:\n%s", s)
	}
}

// Runs the real watch loop against this machine's Docker: it reads only the
// chosen deployment, about once a second.
func TestUsageWatch_ReadsOneDeploymentEverySecond(t *testing.T) {
	if testing.Short() {
		t.Skip("uses docker")
	}
	if err := exec.Command("docker", "image", "inspect", "alpine:latest").Run(); err != nil {
		t.Skip("docker or alpine:latest not available")
	}
	stamp := strings.ReplaceAll(time.Now().Format("150405.000"), ".", "")
	mine, theirs := "berth-watch-a-"+stamp, "berth-watch-b-"+stamp
	var ids []string
	for _, dep := range []string{mine, theirs} {
		out, err := exec.Command("docker", "run", "-d", "--rm", "--label", "mountabo.deployment="+dep, "alpine:latest", "sleep", "60").Output()
		if err != nil {
			t.Fatalf("docker run: %v", err)
		}
		ids = append(ids, strings.TrimSpace(string(out)))
	}
	t.Cleanup(func() { _ = exec.Command("docker", append([]string{"rm", "-f"}, ids...)...).Run() })

	cmd := exec.Command("bash", "-c", usageWatch(mine))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

	var readings []usecase.UsageReading
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = scanReadings(stdout, func(r usecase.UsageReading) {
			if len(readings) < 3 {
				readings = append(readings, r)
				if len(readings) == 3 {
					_ = cmd.Process.Kill()
				}
			}
		})
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("no readings within 15s")
	}
	if len(readings) != 3 {
		t.Fatalf("got %d readings", len(readings))
	}
	for _, r := range readings {
		if len(r.Containers) != 1 || r.Containers[0].DeploymentID != mine {
			t.Errorf("reading = %+v", r.Containers)
		}
	}
	if gap := readings[2].Uptime - readings[0].Uptime; gap < 1.5 || gap > 4 {
		t.Errorf("3 readings spanned %.2fs, want about 2", gap)
	}
}
