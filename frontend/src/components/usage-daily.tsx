"use client";

import { useEffect, useRef, useState } from "react";
import { type DailyUsage, type DayTotal, dayLabel, fetchDailyUsage, fmtHours, fmtTick, monthLabel } from "@/lib/usage";

// DailyUsageView shows a deployment's CPU-hours and GB-hours for each of the
// last 30 UTC days and the month so far: the units hosting platforms bill in.
export function DailyUsageView({ owner, repo, environment }: { owner: string; repo: string; environment: string }) {
  const [daily, setDaily] = useState<DailyUsage | null | undefined>(undefined);

  useEffect(() => {
    const ctrl = new AbortController();
    const load = () =>
      fetchDailyUsage(owner, repo, environment, ctrl.signal).then((d) => {
        if (!ctrl.signal.aborted) setDaily((prev) => d ?? (prev === undefined ? null : prev));
      });
    load();
    const id = setInterval(load, 60_000);
    return () => {
      ctrl.abort();
      clearInterval(id);
    };
  }, [owner, repo, environment]);

  if (daily === undefined) return <p className="text-[13px] text-muted">Reading usage…</p>;
  if (daily === null) {
    return <p className="text-[13px] text-muted">Couldn&apos;t read usage from berth. Try again in a moment.</p>;
  }

  const today = daily.days.at(-1)?.day;
  const recorded = daily.days.filter((d) => d.measuredHours > 0);

  return (
    <div className="space-y-5">
      <div className="grid grid-cols-1 gap-px overflow-hidden rounded-lg border border-line bg-line sm:grid-cols-3">
        <Tile label={`CPU-hours, ${monthLabel(daily.month)}`} value={fmtHours(daily.monthTotal.cpuHours)} />
        <Tile label={`GB-hours, ${monthLabel(daily.month)}`} value={fmtHours(daily.monthTotal.gbHours)} />
        <Tile label="hours measured this month" value={fmtHours(daily.monthTotal.measuredHours)} />
      </div>
      <p className="text-[12px] leading-5 text-muted">
        A CPU-hour is one CPU core fully busy for an hour. A GB-hour is 1 GB (1024 MB) of memory in use for an hour.
        Days run midnight to midnight UTC; today counts up to now. Hours measured is how long berth was reading this
        app&apos;s containers.
      </p>

      <BarCard
        title="CPU-hours per day"
        days={daily.days}
        value={(d) => d.cpuHours}
        unit="CPU-hours"
        today={today}
      />
      <BarCard
        title="GB-hours per day"
        days={daily.days}
        value={(d) => d.gbHours}
        unit="GB-hours"
        today={today}
      />

      <details className="rounded-lg border border-line bg-surface">
        <summary className="cursor-pointer px-5 py-3 text-[13px] font-medium text-body hover:text-cream">
          {`Each day (${recorded.length} with usage)`}
        </summary>
        <div className="overflow-x-auto border-t border-line">
          <table className="w-full text-left text-[13px]">
            <thead>
              <tr className="text-[12px] text-muted">
                <th className="px-5 py-2 font-medium">day (UTC)</th>
                <th className="whitespace-nowrap px-5 py-2 text-right font-medium">CPU-hours</th>
                <th className="whitespace-nowrap px-5 py-2 text-right font-medium">GB-hours</th>
                <th className="whitespace-nowrap px-5 py-2 text-right font-medium">hours measured</th>
              </tr>
            </thead>
            <tbody>
              {[...daily.days].reverse().map((d) => (
                <tr key={d.day} className="border-t border-line">
                  <td className="px-5 py-2 text-body">{d.day === today ? `${dayLabel(d.day)} (today)` : dayLabel(d.day)}</td>
                  <td className="data px-5 py-2 text-right tabular-nums text-body">{fmtHours(d.cpuHours)}</td>
                  <td className="data px-5 py-2 text-right tabular-nums text-body">{fmtHours(d.gbHours)}</td>
                  <td className="data px-5 py-2 text-right tabular-nums text-body">{fmtHours(d.measuredHours)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </details>
    </div>
  );
}

function Tile({ label, value }: { label: string; value: string }) {
  return (
    <div className="bg-surface px-5 py-4">
      <p className="text-[12px] text-muted first-letter:uppercase">{label}</p>
      <p className="mt-1.5 text-[20px] font-semibold tabular-nums text-cream">{value}</p>
    </div>
  );
}

const PAD = { top: 12, right: 8, bottom: 26, left: 56 };
const HEIGHT = 180;

// BarCard is one value per day as columns: one series, so no legend; every
// value is in the hover tooltip and the table above.
function BarCard({
  title,
  days,
  value,
  unit,
  today,
}: {
  title: string;
  days: DayTotal[];
  value: (d: DayTotal) => number;
  unit: string;
  today?: string;
}) {
  const box = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(0);
  const [hover, setHover] = useState<number | null>(null);

  useEffect(() => {
    const el = box.current;
    if (!el) return;
    const ro = new ResizeObserver((entries) => setWidth(Math.floor(entries[0].contentRect.width)));
    ro.observe(el);
    return () => ro.disconnect();
  }, []);

  const values = days.map(value);
  const ticks = niceTicks(Math.max(0, ...values));
  const yMax = ticks[ticks.length - 1];
  const plotW = Math.max(0, width - PAD.left - PAD.right);
  const plotH = HEIGHT - PAD.top - PAD.bottom;
  const slot = days.length > 0 ? plotW / days.length : 0;
  const barW = Math.max(2, Math.min(24, slot - 2));
  const y = (v: number) => PAD.top + plotH - (yMax > 0 ? (v / yMax) * plotH : 0);
  const labelEvery = Math.max(1, Math.ceil(days.length / Math.max(2, Math.floor(plotW / 64))));

  const onKey = (e: React.KeyboardEvent) => {
    if (days.length === 0) return;
    if (e.key === "ArrowLeft") setHover((h) => Math.max(0, (h ?? days.length) - 1));
    else if (e.key === "ArrowRight") setHover((h) => Math.min(days.length - 1, (h ?? -1) + 1));
    else if (e.key === "Escape") setHover(null);
    else return;
    e.preventDefault();
  };

  const hd = hover !== null ? days[hover] : null;
  const tipX = hover !== null ? PAD.left + slot * (hover + 0.5) : 0;

  return (
    <div className="rounded-lg border border-line bg-surface px-5 pb-4 pt-4">
      <p className="mb-3 text-[14px] font-medium text-cream">{title}</p>
      <div ref={box} className="relative w-full select-none" style={{ height: HEIGHT }}>
        {width > 0 && (
          <svg
            width={width}
            height={HEIGHT}
            role="img"
            aria-label={`${title}. Use the left and right arrow keys to read each day.`}
            tabIndex={0}
            className="block outline-none focus-visible:ring-1 focus-visible:ring-line-strong"
            onKeyDown={onKey}
            onBlur={() => setHover(null)}
            onPointerLeave={() => setHover(null)}
          >
            {ticks.map((v) => (
              <g key={v}>
                <line x1={PAD.left} x2={width - PAD.right} y1={y(v)} y2={y(v)} stroke="var(--line)" strokeWidth={1} />
                <text x={PAD.left - 8} y={y(v)} dy="0.32em" textAnchor="end" fontSize={11} fill="var(--muted)">
                  {fmtTick(v)}
                </text>
              </g>
            ))}
            {days.map((d, i) => {
              const v = values[i];
              const cx = PAD.left + slot * (i + 0.5);
              const h = Math.max(0, y(0) - y(v));
              return (
                <g key={d.day}>
                  {h > 0 && (
                    <path
                      d={barPath(cx - barW / 2, y(0), barW, h, Math.min(4, barW / 2, h))}
                      fill="var(--series-1)"
                      opacity={hover === null || hover === i ? 1 : 0.55}
                    />
                  )}
                  {i % labelEvery === 0 && (
                    <text x={cx} y={HEIGHT - 6} textAnchor="middle" fontSize={11} fill="var(--muted)">
                      {dayLabel(d.day)}
                    </text>
                  )}
                  {/* hit area: the whole column, wider and taller than the bar */}
                  <rect
                    x={PAD.left + slot * i}
                    y={PAD.top}
                    width={slot}
                    height={plotH}
                    fill="transparent"
                    onPointerEnter={() => setHover(i)}
                  />
                </g>
              );
            })}
          </svg>
        )}
        {hd && (
          <div
            className="pointer-events-none absolute top-2 z-10 rounded-md border border-line bg-surface-2 px-3 py-2 text-[12px] shadow-lg"
            style={tipX > width / 2 ? { right: width - tipX + 10 } : { left: tipX + 10 }}
          >
            <p className="mb-1 whitespace-nowrap text-muted">
              {hd.day === today ? `${dayLabel(hd.day)}, today so far` : dayLabel(hd.day)}
            </p>
            <p className="whitespace-nowrap">
              <span className="font-semibold tabular-nums text-cream">{fmtHours(value(hd))}</span>{" "}
              <span className="text-muted">{unit}</span>
            </p>
            <p className="whitespace-nowrap text-muted">{`${fmtHours(hd.measuredHours)} hours measured`}</p>
          </div>
        )}
      </div>
    </div>
  );
}

// barPath is a column rounded at the top and square at the baseline.
function barPath(x: number, base: number, w: number, h: number, r: number): string {
  const top = base - h;
  return `M${x},${base}V${top + r}Q${x},${top} ${x + r},${top}H${x + w - r}Q${x + w},${top} ${x + w},${top + r}V${base}Z`;
}

// niceTicks picks 3 to 5 ticks from 0 past max, a round step apart.
function niceTicks(max: number): number[] {
  if (!(max > 0)) return [0, 1];
  const raw = max / 4;
  const mag = 10 ** Math.floor(Math.log10(raw));
  const step = [1, 2, 5, 10].map((m) => m * mag).find((x) => x >= raw) ?? 10 * mag;
  const n = Math.max(1, Math.ceil(max / step - 1e-9));
  return Array.from({ length: n + 1 }, (_, i) => i * step);
}
