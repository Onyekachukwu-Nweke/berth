// Container logs read from the Go backend over SSH, one entry per container.
// Two views share this shape:
//   /api/deployments/{owner}/{repo}/{environment}/logs: one deployment's own
//     containers (its app plus what its compose file runs beside it), for
//     anyone who can read the repo. Labels are service names ("app", "redis").
//   /api/servers/{id}/logs: every running container on the box, admins only.
//     Labels read "<repo> · <environment> · <service>"; containers berth did
//     not deploy keep their docker name and have managed=false.

export type ContainerLog = {
  name: string; // docker name, e.g. mtb-2de2337640e1-app-1
  label: string; // what people read
  service?: string;
  state: string; // running, exited, restarting, ...
  managed: boolean;
  owner?: string;
  repo?: string;
  environment?: string;
  lines: string[];
};

async function fetchContainers(url: string, signal?: AbortSignal): Promise<ContainerLog[] | null> {
  try {
    const resp = await fetch(url, { cache: "no-store", signal });
    if (!resp.ok) return null;
    const data = (await resp.json()) as { containers?: ContainerLog[] };
    return (data.containers ?? []).map((c) => ({ ...c, lines: c.lines ?? [] }));
  } catch {
    return null;
  }
}

// fetchDeploymentLogs reads one deployment's container logs. tail bounds lines
// per container (backend default 200, capped at 1000). Null on any failure, so
// the viewer shows an empty state.
export function fetchDeploymentLogs(
  owner: string,
  repo: string,
  environment: string,
  tail = 200,
  signal?: AbortSignal,
): Promise<ContainerLog[] | null> {
  const path = [owner, repo, environment].map(encodeURIComponent).join("/");
  return fetchContainers(`/api/deployments/${path}/logs?tail=${tail}`, signal);
}

// fetchServerLogs reads every running container's logs on a server (admins).
export function fetchServerLogs(serverId: string, tail = 200, signal?: AbortSignal): Promise<ContainerLog[] | null> {
  if (!serverId) return Promise.resolve(null);
  return fetchContainers(`/api/servers/${encodeURIComponent(serverId)}/logs?tail=${tail}`, signal);
}

// LOG_TS matches docker's leading RFC3339 timestamp (added by
// `docker logs --timestamps`): a date, a time with optional fractional seconds,
// and a UTC "Z" or numeric offset, followed by the rest of the line.
const LOG_TS = /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2}))\s+([\s\S]*)$/;

// splitLogTimestamp separates a line's leading timestamp from its message so the
// viewer can lead with and emphasise the date and time. A line with no
// recognisable timestamp (a wrapped continuation, or a header) comes back with
// an empty ts and the whole line as text.
export function splitLogTimestamp(line: string): { ts: string; text: string } {
  const clean = line.startsWith("﻿") ? line.slice(1) : line; // GitHub job logs prefix a BOM
  const m = LOG_TS.exec(clean);
  if (!m) return { ts: "", text: clean };
  return { ts: m[1], text: m[2] };
}

// formatLogTimestamp renders an ISO timestamp as "YYYY-MM-DD HH:MM:SS" in UTC,
// to seconds, for a compact, readable date and time. Returns the raw value when
// it cannot be parsed.
export function formatLogTimestamp(ts: string): string {
  const d = new Date(ts);
  if (Number.isNaN(d.getTime())) return ts;
  const p = (n: number) => String(n).padStart(2, "0");
  return `${d.getUTCFullYear()}-${p(d.getUTCMonth() + 1)}-${p(d.getUTCDate())} ${p(d.getUTCHours())}:${p(d.getUTCMinutes())}:${p(d.getUTCSeconds())}`;
}
