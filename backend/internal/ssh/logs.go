package ssh

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

var _ usecase.LogInspector = (*Client)(nil)

// containerMark starts the header line printed before each container's logs. It
// is the ASCII record separator, which no ordinary log line begins with, so a
// container's own output can never be mistaken for a header.
const containerMark = "\x1e"

// emitLogsFn prints one container's header and its recent logs. The header is
// the mark followed by tab-separated fields: name, state, compose project,
// compose service, and the mountabo.deployment ownership label. --timestamps
// prefixes every log line with its RFC3339 UTC time so the viewer can lead with
// the date and time of each entry.
//
// %[1]d is the bounded tail count.
const emitLogsFn = `emit() {
  meta=$(docker inspect --format '{{.Name}}{{"\t"}}{{.State.Status}}{{"\t"}}{{index .Config.Labels "com.docker.compose.project"}}{{"\t"}}{{index .Config.Labels "com.docker.compose.service"}}{{"\t"}}{{index .Config.Labels "mountabo.deployment"}}' "$1" 2>/dev/null) || return 0
  printf '\036%%s\n' "$meta"
  docker logs --timestamps --tail %[1]d "$1" 2>&1 || echo "(could not read logs for this container)"
}
`

// serverLogsScript prints every running container on the box. It runs as the
// berth user (a member of the docker group from bootstrap), no sudo. Without
// Docker, or with nothing running, it prints nothing.
const serverLogsScript = `command -v docker >/dev/null 2>&1 || exit 0
` + emitLogsFn + `for id in $(docker ps -q 2>/dev/null); do emit "$id"; done
`

// deploymentLogsScript prints only one deployment's containers: those in its
// compose project, those carrying its ownership label, and a plain docker run
// container named for it (older ones predate the label). Stopped containers are
// included, since a crashed app is when its logs matter most.
//
// %[2]s is the deployment id, validated to a shell-safe charset by the caller.
const deploymentLogsScript = `command -v docker >/dev/null 2>&1 || exit 0
` + emitLogsFn + `ids=$( {
  docker ps -aq --filter "label=com.docker.compose.project=%[2]s"
  docker ps -aq --filter "label=mountabo.deployment=%[2]s"
  docker ps -aq --filter "name=^/?%[2]s$"
} 2>/dev/null | awk '!seen[$0]++')
for id in $ids; do emit "$id"; done
`

// safeDeploymentID is the charset DeriveDeploymentID produces, with room for
// docker's other name characters. Anything else is refused rather than quoted,
// since the id lands in a shell script and a filter regex.
var safeDeploymentID = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]*$`)

// Logs returns the recent logs of every running container on the box.
func (c *Client) Logs(ctx context.Context, t usecase.SSHTarget, tail int) ([]usecase.ContainerLog, error) {
	out, err := c.runOutput(ctx, t, fmt.Sprintf(serverLogsScript, tail))
	if err != nil {
		return nil, fmt.Errorf("read logs: %w", err)
	}
	return parseContainerLogs(out), nil
}

// DeploymentLogs returns the recent logs of one deployment's containers.
func (c *Client) DeploymentLogs(ctx context.Context, t usecase.SSHTarget, deploymentID string, tail int) ([]usecase.ContainerLog, error) {
	if !safeDeploymentID.MatchString(deploymentID) {
		return nil, fmt.Errorf("invalid deployment id %q", deploymentID)
	}
	out, err := c.runOutput(ctx, t, fmt.Sprintf(deploymentLogsScript, tail, deploymentID))
	if err != nil {
		return nil, fmt.Errorf("read logs: %w", err)
	}
	return parseContainerLogs(out), nil
}

// parseContainerLogs splits the scripts' output into containers at each header
// line. Output before the first header carries no container and is dropped.
func parseContainerLogs(out string) []usecase.ContainerLog {
	containers := []usecase.ContainerLog{}
	for _, line := range splitLogLines(out) {
		if strings.HasPrefix(line, containerMark) {
			f := strings.Split(strings.TrimPrefix(line, containerMark), "\t")
			for len(f) < 5 {
				f = append(f, "")
			}
			containers = append(containers, usecase.ContainerLog{
				Name:         strings.TrimPrefix(f[0], "/"),
				State:        f[1],
				Project:      label(f[2]),
				Service:      label(f[3]),
				DeploymentID: label(f[4]),
				Lines:        []string{},
			})
			continue
		}
		if n := len(containers); n > 0 {
			containers[n-1].Lines = append(containers[n-1].Lines, line)
		}
	}
	return containers
}

// label reads a docker template label value; a missing label can render as
// "<no value>" depending on the template path, which means empty.
func label(v string) string {
	v = strings.TrimSpace(v)
	if v == "<no value>" {
		return ""
	}
	return v
}

// splitLogLines turns the combined command output into lines, dropping a single
// trailing blank line so the slice carries no empty tail entry.
func splitLogLines(out string) []string {
	out = strings.ReplaceAll(out, "\r\n", "\n")
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return []string{}
	}
	return lines
}
