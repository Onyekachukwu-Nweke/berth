package ssh

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

func TestSplitLogLines(t *testing.T) {
	out := "shop-main\r\nstarting up\nlistening on :3000\n"
	got := splitLogLines(out)
	want := []string{"shop-main", "starting up", "listening on :3000"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("splitLogLines = %v, want %v", got, want)
	}
}

func TestSplitLogLinesEmpty(t *testing.T) {
	if got := splitLogLines(""); len(got) != 0 {
		t.Errorf("splitLogLines(\"\") = %v, want empty", got)
	}
	if got := splitLogLines("\n"); len(got) != 0 {
		t.Errorf("splitLogLines(newline) = %v, want empty", got)
	}
}

func TestParseContainerLogs(t *testing.T) {
	out := "noise before any header\n" +
		"\x1e/mtb-aaa-app-1\trunning\tmtb-aaa\tapp\tmtb-aaa\n" +
		"2026-12-03T13:31:04Z listening on :3000\r\n" +
		"\x1e/crunchies-ui\texited\t<no value>\t\t\n" +
		"\x1e/mtb-bbb\trunning\n" +
		"2026-12-03T13:31:05Z ready\n"
	got := parseContainerLogs(out)
	want := []usecase.ContainerLog{
		{Name: "mtb-aaa-app-1", State: "running", Project: "mtb-aaa", Service: "app", DeploymentID: "mtb-aaa", Lines: []string{"2026-12-03T13:31:04Z listening on :3000"}},
		{Name: "crunchies-ui", State: "exited", Lines: []string{}},
		{Name: "mtb-bbb", State: "running", Lines: []string{"2026-12-03T13:31:05Z ready"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseContainerLogs =\n%+v\nwant\n%+v", got, want)
	}
}

func TestParseContainerLogsEmpty(t *testing.T) {
	if got := parseContainerLogs(""); len(got) != 0 {
		t.Errorf("parseContainerLogs(\"\") = %v, want empty", got)
	}
}

// The scripts must render: a stray verb would corrupt them silently.
func TestLogsScriptsRender(t *testing.T) {
	for name, s := range map[string]string{
		"server":     fmt.Sprintf(serverLogsScript, 200),
		"deployment": deploymentLogsScript("mtb-aaa", 200),
	} {
		if strings.Contains(s, "%!") {
			t.Errorf("%s script has a bad format verb:\n%s", name, s)
		}
		if !strings.Contains(s, "--tail 200") || !strings.Contains(s, `printf '\036%s\n'`) {
			t.Errorf("%s script did not render as expected:\n%s", name, s)
		}
	}
	if s := deploymentLogsScript("mtb-aaa", 200); !strings.Contains(s, "label=com.docker.compose.project=mtb-aaa") || !strings.Contains(s, "name=^/?mtb-aaa$") {
		t.Errorf("deployment script does not select by the id:\n%s", s)
	}
}

func TestDeploymentLogsRefusesUnsafeID(t *testing.T) {
	c := &Client{}
	for _, id := range []string{"", "mtb-a; rm -rf /", "$(id)", "MTB-A", "a b"} {
		if _, err := c.DeploymentLogs(context.Background(), usecase.SSHTarget{}, id, 10); err == nil {
			t.Errorf("DeploymentLogs(%q) accepted an unsafe id", id)
		}
	}
}

func TestDeploymentPortsScript(t *testing.T) {
	s := deploymentPortsScript("mtb-aaa")
	if strings.Contains(s, "%!") || strings.Contains(s, "docker ps -aq") {
		t.Errorf("ports script should render and read running containers only:\n%s", s)
	}
	for _, want := range []string{"label=com.docker.compose.project=mtb-aaa", "label=mountabo.deployment=mtb-aaa", "name=^/?mtb-aaa$", ".HostPort"} {
		if !strings.Contains(s, want) {
			t.Errorf("ports script missing %q:\n%s", want, s)
		}
	}
}

func TestParsePorts(t *testing.T) {
	got := parsePorts("3000\n6379\n3000\n\nnot-a-port\n0\n70000\n80\n")
	want := []int{80, 3000, 6379}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parsePorts = %v, want %v", got, want)
	}
}

func TestDeploymentPortsRefusesUnsafeID(t *testing.T) {
	if _, err := (&Client{}).DeploymentPorts(context.Background(), usecase.SSHTarget{}, "x; reboot"); err == nil {
		t.Error("DeploymentPorts accepted an unsafe id")
	}
}
