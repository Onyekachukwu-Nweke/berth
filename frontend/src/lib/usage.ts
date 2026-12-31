// CPU and memory used by a deployment's services, from the Go backend. Berth
// reads every container every 15 seconds and keeps the history; the live view
// streams a reading about every second while it is open.

export type UsageRange = "1h" | "24h" | "7d" | "30d";

export const USAGE_RANGES: { key: UsageRange; label: string }[] = [
  { key: "1h", label: "1 hour" },
  { key: "24h", label: "24 hours" },
  { key: "7d", label: "7 days" },
  { key: "30d", label: "30 days" },
];

// One bucket of one service. cpu is the average number of busy cores over the
// bucket (1 = one full core), cpuPeak the most over any 15-second reading.
// mem is the average memory in use in bytes, memPeak the most at any reading.
// memLimit is 0 when the service has no memory limit.
export type UsageSample = {
  t: string;
  cpu: number;
  cpuPeak: number;
  mem: number;
  memPeak: number;
  memLimit: number;
};

export type ServiceUsage = { service: string; samples: UsageSample[] };

export type UsageReport = {
  range: UsageRange;
  from: string;
  to: string;
  // Bucket width in seconds.
  step: number;
  services: ServiceUsage[];
};

// One live reading: what each running service used over the last second.
export type LiveUsage = {
  t: string;
  services: { service: string; cpu: number; mem: number; memLimit: number }[];
};

export function usagePath(owner: string, repo: string, environment: string): string {
  return `/api/deployments/${encodeURIComponent(owner)}/${encodeURIComponent(repo)}/${encodeURIComponent(environment)}/usage`;
}

// fetchUsage reads a deployment's usage over a range. It returns null when the
// backend can't be reached or refuses, so the panel can say so.
export async function fetchUsage(
  owner: string,
  repo: string,
  environment: string,
  range: UsageRange,
  signal?: AbortSignal,
): Promise<UsageReport | null> {
  try {
    const resp = await fetch(`${usagePath(owner, repo, environment)}?range=${range}`, { cache: "no-store", signal });
    if (!resp.ok) return null;
    return (await resp.json()) as UsageReport;
  } catch {
    return null;
  }
}

// fmtCores shows a number of busy cores, e.g. "0.25 cores".
export function fmtCores(v: number): string {
  if (!Number.isFinite(v) || v <= 0) return "0 cores";
  if (v < 0.01) return "<0.01 cores";
  const n = v >= 10 ? v.toFixed(1) : v.toFixed(2);
  return `${n} ${v === 1 ? "core" : "cores"}`;
}

// fmtBytes shows memory in binary units, e.g. "64 MB" for 64 MiB, which is
// what docker stats and most dashboards mean by MB.
export function fmtBytes(v: number): string {
  if (!Number.isFinite(v) || v <= 0) return "0 MB";
  const mb = v / (1 << 20);
  if (mb < 1) return `${Math.max(1, Math.round(v / 1024))} KB`;
  if (mb < 1024) return `${mb < 10 ? mb.toFixed(1) : Math.round(mb)} MB`;
  return `${(mb / 1024).toFixed(2)} GB`;
}
