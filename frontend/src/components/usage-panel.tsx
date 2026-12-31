"use client";

import { useEffect, useMemo, useRef, useState } from "react";
import { DailyUsageView } from "@/components/usage-daily";
import {
  type LiveUsage,
  type UsageRange,
  type UsageReport,
  USAGE_RANGES,
  fetchUsage,
  fmtBytes,
  fmtCores,
  usagePath,
} from "@/lib/usage";

// UsagePanel charts what a deployment's services use: CPU (busy cores) and
// memory, live (a reading about every second) or over 1 hour to 30 days.

type View = "live" | UsageRange | "daily";

type Point = { t: number; v: number };
type Series = { name: string; color: string; points: Point[] };

const SLOTS = 8;
const LIVE_WINDOW_MS = 5 * 60 * 1000;

export function UsagePanel({ owner, repo, environment }: { owner: string; repo: string; environment: string }) {
  const [view, setView] = useState<View>("1h");
  const colors = useServiceColors();

  return (
    <div className="space-y-5">
      <div className="flex flex-wrap items-center gap-2" role="group" aria-label="time range">
        {[{ key: "live" as const, label: "Live" }, ...USAGE_RANGES, { key: "daily" as const, label: "Daily totals" }].map((r) => (
          <button
            key={r.key}
            onClick={() => setView(r.key)}
            aria-pressed={view === r.key}
            className={`rounded-md border px-3 py-1.5 text-[13px] font-medium transition-colors ${
              view === r.key
                ? "border-line-strong bg-surface-2 text-cream"
                : "border-line text-muted hover:border-line-strong hover:text-cream"
            }`}
          >
            {r.key === "live" && <span className="mr-1.5 inline-block h-1.5 w-1.5 rounded-full bg-ok align-middle" />}
            {r.label}
          </button>
        ))}
      </div>

      {view === "live" ? (
        <LiveUsageView key={`${owner}/${repo}/${environment}`} owner={owner} repo={repo} environment={environment} colors={colors} />
      ) : view === "daily" ? (
        <DailyUsageView owner={owner} repo={repo} environment={environment} />
      ) : (
        <HistoryView owner={owner} repo={repo} environment={environment} range={view} colors={colors} />
      )}
    </div>
  );
}

// useServiceColors gives each service a series colour the first time it is
// seen and keeps it, so switching ranges never repaints a service.
function useServiceColors() {
  const map = useRef(new Map<string, number>());
  return (service: string): number => {
    let slot = map.current.get(service);
    if (slot === undefined) {
      slot = map.current.size;
      map.current.set(service, slot);
    }
    return slot;
  };
}

function seriesColor(slot: number): string {
  return slot < SLOTS ? `var(--series-${slot + 1})` : "var(--muted)";
}

// foldServices keeps the seven busiest services and adds the rest together as
// "other", so a chart never needs more colours than it has.
function foldServices<T extends { service: string }>(
  items: T[],
  weight: (x: T) => number,
  merge: (rest: T[]) => T,
): T[] {
  if (items.length <= SLOTS) return items;
  const sorted = [...items].sort((a, b) => weight(b) - weight(a));
  const keep = sorted.slice(0, SLOTS - 1);
  return [...keep.sort((a, b) => a.service.localeCompare(b.service)), merge(sorted.slice(SLOTS - 1))];
}

function HistoryView({
  owner,
  repo,
  environment,
  range,
  colors,
}: {
  owner: string;
  repo: string;
  environment: string;
  range: UsageRange;
  colors: (service: string) => number;
}) {
  // undefined until the first answer; null when berth couldn't be read and
  // there is nothing to show. A refresh that fails keeps the last report.
  const [report, setReport] = useState<UsageReport | null | undefined>(undefined);
  const loading = report != null && report.range !== range;

  useEffect(() => {
    const ctrl = new AbortController();
    const load = () =>
      fetchUsage(owner, repo, environment, range, ctrl.signal).then((r) => {
        if (ctrl.signal.aborted) return;
        setReport((prev) => r ?? (prev === undefined ? null : prev));
      });
    load();
    // Refresh while open: new readings land every 15 seconds.
    const id = setInterval(load, range === "1h" ? 15_000 : 60_000);
    return () => {
      ctrl.abort();
      clearInterval(id);
    };
  }, [owner, repo, environment, range]);

  if (report === undefined) {
    return <p className="text-[13px] text-muted">Reading usage…</p>;
  }
  if (report === null) {
    return <p className="text-[13px] text-muted">Couldn&apos;t read usage from berth. Try again in a moment.</p>;
  }

  const services = foldServices(
    report.services,
    (s) => s.samples.reduce((n, x) => n + x.cpu, 0),
    (rest) => {
      const byT = new Map<string, (typeof rest)[0]["samples"][0]>();
      for (const s of rest) {
        for (const x of s.samples) {
          const cur = byT.get(x.t);
          byT.set(
            x.t,
            cur
              ? {
                  t: x.t,
                  cpu: cur.cpu + x.cpu,
                  cpuPeak: cur.cpuPeak + x.cpuPeak,
                  mem: cur.mem + x.mem,
                  memPeak: cur.memPeak + x.memPeak,
                  memLimit: cur.memLimit && x.memLimit ? cur.memLimit + x.memLimit : 0,
                }
              : { ...x },
          );
        }
      }
      return { service: "other", samples: [...byT.values()].sort((a, b) => a.t.localeCompare(b.t)) };
    },
  );

  const from = Date.parse(report.from);
  const to = Date.parse(report.to);
  const stepMs = report.step * 1000;
  const slotOf = (name: string) => (name === "other" && report.services.length > SLOTS ? SLOTS : colors(name));
  const cpu: Series[] = services.map((s) => ({
    name: s.service,
    color: seriesColor(slotOf(s.service)),
    points: s.samples.map((x) => ({ t: Date.parse(x.t), v: x.cpu })),
  }));
  const mem: Series[] = services.map((s) => ({
    name: s.service,
    color: seriesColor(slotOf(s.service)),
    points: s.samples.map((x) => ({ t: Date.parse(x.t), v: x.mem })),
  }));
  const limit = services.length === 1 ? (services[0].samples.at(-1)?.memLimit ?? 0) : 0;

  if (services.length === 0) {
    return (
      <div className="rounded-lg border border-line bg-surface px-5 py-8 text-center">
        <p className="text-[14px] font-medium text-cream">No usage recorded in this range yet</p>
        <p className="mx-auto mt-1 max-w-md text-[13px] leading-6 text-muted">
          Berth reads this app&apos;s containers every 15 seconds while they run. The first numbers show up about 30
          seconds after the app starts.
        </p>
      </div>
    );
  }

  const rows = services.map((s) => {
    const secs = s.samples.length;
    const avg = (f: (x: (typeof s.samples)[0]) => number) => s.samples.reduce((n, x) => n + f(x), 0) / Math.max(1, secs);
    return {
      name: s.service,
      color: seriesColor(slotOf(s.service)),
      cells: [
        fmtCores(avg((x) => x.cpu)),
        fmtCores(Math.max(0, ...s.samples.map((x) => x.cpuPeak))),
        fmtBytes(avg((x) => x.mem)),
        fmtBytes(Math.max(0, ...s.samples.map((x) => x.memPeak))),
        s.samples.at(-1)?.memLimit ? fmtBytes(s.samples.at(-1)!.memLimit) : "none",
      ],
    };
  });

  return (
    <div className={`space-y-5 transition-opacity ${loading ? "opacity-60" : ""}`}>
      <ChartCard
        title="CPU"
        hint="Busy cores, averaged per point. 1 core means one CPU core fully busy."
        series={cpu}
        from={from}
        to={to}
        stepMs={stepMs}
        format={fmtCores}
        range={range}
      />
      <ChartCard
        title="Memory"
        hint="Memory in use, without the file cache the system can free."
        series={mem}
        from={from}
        to={to}
        stepMs={stepMs}
        format={fmtBytes}
        range={range}
        limit={limit}
        bytes
      />
      <UsageTable
        caption={`Per service over the last ${USAGE_RANGES.find((r) => r.key === range)?.label ?? range}`}
        headers={["average CPU", "peak CPU", "average memory", "peak memory", "memory limit"]}
        rows={rows}
      />
    </div>
  );
}

type LiveState = "connecting" | "live" | "ended";

function LiveUsageView({
  owner,
  repo,
  environment,
  colors,
}: {
  owner: string;
  repo: string;
  environment: string;
  colors: (service: string) => number;
}) {
  const [readings, setReadings] = useState<LiveUsage[]>([]);
  const [state, setState] = useState<LiveState>("connecting");
  const [reason, setReason] = useState("");
  const [session, setSession] = useState(0);

  useEffect(() => {
    const es = new EventSource(`${usagePath(owner, repo, environment)}/live`);
    es.onmessage = (e) => {
      try {
        const reading = JSON.parse(e.data) as LiveUsage;
        setState("live");
        setReadings((prev) => {
          const cutoff = Date.parse(reading.t) - LIVE_WINDOW_MS;
          // Kept in time order, so a late reading can't draw a line backwards.
          return [...prev.filter((r) => Date.parse(r.t) >= cutoff), reading].sort(
            (a, b) => Date.parse(a.t) - Date.parse(b.t),
          );
        });
      } catch {
        // a malformed event is skipped
      }
    };
    es.addEventListener("end", (e) => {
      setReason((e as MessageEvent).data || "paused");
      setState("ended");
      es.close();
    });
    es.onerror = () => {
      setReason("lost the connection");
      setState("ended");
      es.close();
    };
    return () => es.close();
  }, [owner, repo, environment, session]);

  const resume = () => {
    setState("connecting");
    setSession((n) => n + 1);
  };

  const names = useMemo(() => {
    const set = new Set<string>();
    for (const r of readings) for (const s of r.services) set.add(s.service);
    return [...set].sort();
  }, [readings]);

  const last = readings.at(-1);
  const to = last ? Date.parse(last.t) : 0;
  const from = to - LIVE_WINDOW_MS;
  const build = (pick: (s: LiveUsage["services"][0]) => number): Series[] =>
    names.map((name) => ({
      name,
      color: seriesColor(colors(name)),
      points: readings.flatMap((r) => {
        const s = r.services.find((x) => x.service === name);
        return s ? [{ t: Date.parse(r.t), v: pick(s) }] : [];
      }),
    }));

  const status = (
    <div className="flex flex-wrap items-center gap-3 text-[13px]">
      {state === "ended" ? (
        <>
          <span className="text-muted">Live view stopped: {reason}.</span>
          <button
            onClick={resume}
            className="rounded-md border border-line px-3 py-1.5 font-medium text-body transition-colors hover:border-line-strong hover:text-cream"
          >
            Resume
          </button>
        </>
      ) : (
        <span className="text-muted">
          {state === "connecting"
            ? "Connecting to the server…"
            : "Updating every second. Shows the last 5 minutes; stops after 15 minutes."}
        </span>
      )}
    </div>
  );

  if (!last) {
    return status;
  }
  if (last.services.length === 0 && names.length === 0) {
    return (
      <div className="space-y-4">
        {status}
        <p className="text-[13px] text-muted">No container of this deployment is running.</p>
      </div>
    );
  }

  const rows = names.map((name) => {
    const s = last.services.find((x) => x.service === name);
    return {
      name,
      color: seriesColor(colors(name)),
      cells: s
        ? [fmtCores(s.cpu), fmtBytes(s.mem), s.memLimit ? fmtBytes(s.memLimit) : "none"]
        : ["stopped", "–", "–"],
    };
  });
  const limit = names.length === 1 ? (last.services[0]?.memLimit ?? 0) : 0;

  return (
    <div className="space-y-5">
      {status}
      <ChartCard
        title="CPU"
        hint="Busy cores over each second. 1 core means one CPU core fully busy."
        series={build((s) => s.cpu)}
        from={from}
        to={to}
        stepMs={1000}
        format={fmtCores}
        range="live"
      />
      <ChartCard
        title="Memory"
        hint="Memory in use, without the file cache the system can free."
        series={build((s) => s.mem)}
        from={from}
        to={to}
        stepMs={1000}
        format={fmtBytes}
        range="live"
        limit={limit}
        bytes
      />
      <UsageTable caption="Right now" headers={["CPU", "memory", "memory limit"]} rows={rows} />
    </div>
  );
}

function UsageTable({
  caption,
  headers,
  rows,
}: {
  caption: string;
  headers: string[];
  rows: { name: string; color: string; cells: string[] }[];
}) {
  return (
    <div className="overflow-x-auto rounded-lg border border-line bg-surface">
      <table className="w-full text-left text-[13px]">
        <caption className="px-5 pt-4 text-left text-[12px] text-muted">{caption}</caption>
        <thead>
          <tr className="text-[12px] text-muted">
            <th className="px-5 py-2 font-medium">service</th>
            {headers.map((h) => (
              <th key={h} className="whitespace-nowrap px-5 py-2 text-right font-medium">
                {h}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((r) => (
            <tr key={r.name} className="border-t border-line">
              <td className="px-5 py-2.5">
                <span className="flex items-center gap-2 font-medium text-cream">
                  <span aria-hidden className="inline-block h-0.5 w-3 rounded-full" style={{ background: r.color }} />
                  <span className="data">{r.name}</span>
                </span>
              </td>
              {r.cells.map((c, i) => (
                <td key={i} className="data px-5 py-2.5 text-right text-body tabular-nums">
                  {c}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

// ---- line chart ----

const PAD = { top: 12, right: 16, bottom: 26, left: 64 };
const HEIGHT = 200;

function ChartCard(props: {
  title: string;
  hint: string;
  series: Series[];
  from: number;
  to: number;
  stepMs: number;
  format: (v: number) => string;
  range: View;
  limit?: number;
  bytes?: boolean;
}) {
  const { title, hint, series } = props;
  return (
    <div className="rounded-lg border border-line bg-surface px-5 pb-4 pt-4">
      <div className="mb-3 flex flex-wrap items-baseline justify-between gap-2">
        <div>
          <p className="text-[14px] font-medium text-cream">{title}</p>
          <p className="text-[12px] text-muted">{hint}</p>
        </div>
        {series.length > 1 && (
          <ul className="flex flex-wrap gap-x-4 gap-y-1 text-[12px] text-body" aria-label={`${title} legend`}>
            {series.map((s) => (
              <li key={s.name} className="flex items-center gap-1.5">
                <span aria-hidden className="inline-block h-0.5 w-3 rounded-full" style={{ background: s.color }} />
                <span className="data">{s.name}</span>
              </li>
            ))}
          </ul>
        )}
      </div>
      <LineChart {...props} />
    </div>
  );
}

function LineChart({
  title,
  series,
  from,
  to,
  stepMs,
  format,
  range,
  limit = 0,
  bytes = false,
}: {
  title: string;
  series: Series[];
  from: number;
  to: number;
  stepMs: number;
  format: (v: number) => string;
  range: View;
  limit?: number;
  bytes?: boolean;
}) {
  const box = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(0);
  const [hover, setHover] = useState<number | null>(null); // index into times

  useEffect(() => {
    const el = box.current;
    if (!el) return;
    const ro = new ResizeObserver((entries) => setWidth(Math.floor(entries[0].contentRect.width)));
    ro.observe(el);
    return () => ro.disconnect();
  }, []);

  const times = useMemo(() => {
    const set = new Set<number>();
    for (const s of series) for (const p of s.points) set.add(p.t);
    return [...set].sort((a, b) => a - b);
  }, [series]);

  const dataMax = Math.max(0, ...series.flatMap((s) => s.points.map((p) => p.v)));
  const top = Math.max(dataMax, limit && limit < dataMax * 4 ? limit : 0);
  const yTicks = niceTicks(top, bytes ? (top >= 2 ** 30 ? 2 ** 30 : 2 ** 20) : 1);
  const yMax = yTicks[yTicks.length - 1];
  const plotW = Math.max(0, width - PAD.left - PAD.right);
  const plotH = HEIGHT - PAD.top - PAD.bottom;
  const span = Math.max(1, to - from);
  const x = (t: number) => PAD.left + ((t - from) / span) * plotW;
  const y = (v: number) => PAD.top + plotH - (yMax > 0 ? (v / yMax) * plotH : 0);
  const xTicks = timeTicks(from, to, width < 480 ? 3 : 5);
  // A gap wider than this between two points is time nothing was recorded.
  const gap = stepMs * 2.5;

  const hoverT = hover !== null ? times[hover] : null;
  const onMove = (clientX: number) => {
    const el = box.current;
    if (!el || times.length === 0) return;
    const rect = el.getBoundingClientRect();
    const t = from + ((clientX - rect.left - PAD.left) / Math.max(1, plotW)) * span;
    let best = 0;
    for (let i = 1; i < times.length; i++) {
      if (Math.abs(times[i] - t) < Math.abs(times[best] - t)) best = i;
    }
    setHover(best);
  };
  const onKey = (e: React.KeyboardEvent) => {
    if (times.length === 0) return;
    if (e.key === "ArrowLeft") setHover((h) => Math.max(0, (h ?? times.length) - 1));
    else if (e.key === "ArrowRight") setHover((h) => Math.min(times.length - 1, (h ?? -1) + 1));
    else if (e.key === "Escape") setHover(null);
    else return;
    e.preventDefault();
  };

  const tipLeft = hoverT !== null ? x(hoverT) : 0;
  const tipOnLeft = tipLeft > width / 2;

  return (
    <div ref={box} className="relative w-full select-none" style={{ height: HEIGHT }}>
      {width > 0 && (
        <svg
          width={width}
          height={HEIGHT}
          role="img"
          aria-label={`${title} chart. Use the left and right arrow keys to read values.`}
          tabIndex={0}
          className="block outline-none focus-visible:ring-1 focus-visible:ring-line-strong"
          onPointerMove={(e) => onMove(e.clientX)}
          onPointerLeave={() => setHover(null)}
          onKeyDown={onKey}
          onBlur={() => setHover(null)}
        >
          {yTicks.map((v) => (
            <g key={v}>
              <line x1={PAD.left} x2={width - PAD.right} y1={y(v)} y2={y(v)} stroke="var(--line)" strokeWidth={1} />
              <text x={PAD.left - 8} y={y(v)} dy="0.32em" textAnchor="end" fontSize={11} fill="var(--muted)">
                {format(v)}
              </text>
            </g>
          ))}
          {xTicks.map((t) => (
            <text key={t} x={x(t)} y={HEIGHT - 6} textAnchor="middle" fontSize={11} fill="var(--muted)">
              {fmtTime(t, range)}
            </text>
          ))}

          {limit > 0 && limit <= yMax && (
            <g>
              <line
                x1={PAD.left}
                x2={width - PAD.right}
                y1={y(limit)}
                y2={y(limit)}
                stroke="var(--muted)"
                strokeWidth={1.5}
                strokeDasharray="6 4"
              />
              <text x={width - PAD.right} y={y(limit) - 5} textAnchor="end" fontSize={11} fill="var(--muted)">
                {`limit ${format(limit)}`}
              </text>
            </g>
          )}

          {series.map((s) => (
            <g key={s.name}>
              <path
                d={linePath(s.points, x, y, gap)}
                fill="none"
                stroke={s.color}
                strokeWidth={2}
                strokeLinejoin="round"
                strokeLinecap="round"
              />
              {isolated(s.points, gap).map((p) => (
                <circle key={p.t} cx={x(p.t)} cy={y(p.v)} r={2.5} fill={s.color} />
              ))}
            </g>
          ))}

          {hoverT !== null && (
            <g pointerEvents="none">
              <line x1={x(hoverT)} x2={x(hoverT)} y1={PAD.top} y2={PAD.top + plotH} stroke="var(--line-strong)" strokeWidth={1} />
              {series.map((s) => {
                const p = s.points.find((q) => q.t === hoverT);
                return p ? (
                  <circle key={s.name} cx={x(p.t)} cy={y(p.v)} r={4} fill={s.color} stroke="var(--surface)" strokeWidth={2} />
                ) : null;
              })}
            </g>
          )}
        </svg>
      )}

      {hoverT !== null && (
        <div
          className="pointer-events-none absolute top-2 z-10 min-w-[140px] rounded-md border border-line bg-surface-2 px-3 py-2 text-[12px] shadow-lg"
          style={tipOnLeft ? { right: width - tipLeft + 10 } : { left: tipLeft + 10 }}
        >
          <p className="mb-1 text-muted">{fmtTime(hoverT, range, true)}</p>
          {series.map((s) => {
            const p = s.points.find((q) => q.t === hoverT);
            return (
              <p key={s.name} className="flex items-center gap-2">
                <span aria-hidden className="inline-block h-0.5 w-3 shrink-0 rounded-full" style={{ background: s.color }} />
                <span className="font-semibold text-cream tabular-nums">{p ? format(p.v) : "no data"}</span>
                {series.length > 1 && <span className="data text-muted">{s.name}</span>}
              </p>
            );
          })}
        </div>
      )}
    </div>
  );
}

// linePath draws the points as one path, lifting the pen across gaps.
function linePath(points: Point[], x: (t: number) => number, y: (v: number) => number, gap: number): string {
  let d = "";
  let prev: Point | null = null;
  for (const p of points) {
    const move = !prev || p.t - prev.t > gap;
    d += `${move ? "M" : "L"}${x(p.t).toFixed(1)},${y(p.v).toFixed(1)}`;
    prev = p;
  }
  return d;
}

// isolated finds points with no neighbour within gap, which a line can't show.
function isolated(points: Point[], gap: number): Point[] {
  return points.filter((p, i) => {
    const before = i > 0 && p.t - points[i - 1].t <= gap;
    const after = i < points.length - 1 && points[i + 1].t - p.t <= gap;
    return !before && !after;
  });
}

// niceTicks picks 3 to 5 axis ticks from 0 past max, a round step apart (1, 2
// or 5 times a power of ten) counted in unit: 1 for cores, a MB or GB for
// memory, so the axis reads 0, 100, 200 MB rather than 0, 119, 238 MB.
function niceTicks(max: number, unit: number): number[] {
  const v = max / unit;
  if (!(v > 0)) return [0, unit];
  const raw = v / 4;
  const mag = 10 ** Math.floor(Math.log10(raw));
  const step = [1, 2, 5, 10].map((m) => m * mag).find((x) => x >= raw) ?? 10 * mag;
  const n = Math.max(1, Math.ceil(v / step - 1e-9));
  return Array.from({ length: n + 1 }, (_, i) => i * step * unit);
}

function timeTicks(from: number, to: number, count: number): number[] {
  if (!(to > from)) return [];
  const out: number[] = [];
  for (let i = 0; i <= count; i++) {
    if (i === 0 || i === count) continue; // the ends would clip
    out.push(from + ((to - from) * i) / count);
  }
  return out;
}

function fmtTime(t: number, range: View, full = false): string {
  const d = new Date(t);
  if (range === "live") {
    return d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });
  }
  if (range === "1h" || range === "24h") {
    const time = d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
    return full ? `${d.toLocaleDateString([], { month: "short", day: "numeric" })}, ${time}` : time;
  }
  const day = d.toLocaleDateString([], { month: "short", day: "numeric" });
  return full ? `${day}, ${d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })}` : day;
}
