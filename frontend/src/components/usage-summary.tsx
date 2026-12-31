"use client";

import Link from "next/link";
import { useEffect, useState } from "react";
import { PageHeader } from "@/components/page-header";
import { type UsageSummary, fetchUsageSummary, fmtHours, monthLabel, usageSummaryPath } from "@/lib/usage";

function currentMonth(): string {
  const d = new Date();
  return `${d.getUTCFullYear()}-${String(d.getUTCMonth() + 1).padStart(2, "0")}`;
}

function shiftMonth(month: string, by: number): string {
  const [y, m] = month.split("-").map(Number);
  const d = new Date(Date.UTC(y, m - 1 + by, 1));
  return `${d.getUTCFullYear()}-${String(d.getUTCMonth() + 1).padStart(2, "0")}`;
}

export function UsageSummaryView({ isAdmin }: { isAdmin: boolean }) {
  const [month, setMonth] = useState(currentMonth);
  const [summary, setSummary] = useState<UsageSummary | null | undefined>(undefined);
  const loading = summary != null && summary.month !== month;
  const isCurrent = month === currentMonth();

  useEffect(() => {
    const ctrl = new AbortController();
    fetchUsageSummary(month, ctrl.signal).then((s) => {
      if (!ctrl.signal.aborted) setSummary((prev) => s ?? (prev === undefined ? null : prev));
    });
    return () => ctrl.abort();
  }, [month]);

  const button =
    "rounded-md border border-line px-3 py-1.5 text-[13px] font-medium text-body transition-colors hover:border-line-strong hover:text-cream disabled:opacity-40 disabled:hover:border-line disabled:hover:text-body";

  return (
    <div className="space-y-6">
      <PageHeader
        title="Usage"
        description="CPU-hours and GB-hours each deployment used, per calendar month in UTC."
      >
        <button className={button} onClick={() => setMonth((m) => shiftMonth(m, -1))} aria-label="previous month">
          ←
        </button>
        <span className="min-w-[132px] text-center text-[13px] font-medium text-cream">{monthLabel(month)}</span>
        <button
          className={button}
          onClick={() => setMonth((m) => shiftMonth(m, 1))}
          disabled={isCurrent}
          aria-label="next month"
        >
          →
        </button>
        <a className={button} href={usageSummaryPath(month, true)} download>
          Download CSV
        </a>
      </PageHeader>

      {summary === undefined ? (
        <p className="text-[13px] text-muted">Reading usage…</p>
      ) : summary === null ? (
        <p className="text-[13px] text-muted">Couldn&apos;t read usage from berth. Try again in a moment.</p>
      ) : (
        <div className={`space-y-5 transition-opacity ${loading ? "opacity-60" : ""}`}>
          <div className="grid grid-cols-1 gap-px overflow-hidden rounded-lg border border-line bg-line sm:grid-cols-3">
            <Tile label="CPU-hours" value={fmtHours(summary.total.cpuHours)} />
            <Tile label="GB-hours" value={fmtHours(summary.total.gbHours)} />
            <Tile label="deployments with usage" value={String(summary.deployments.length)} />
          </div>
          <p className="text-[12px] leading-5 text-muted">
            {`A CPU-hour is one CPU core fully busy for an hour. A GB-hour is 1 GB (1024 MB) of memory in use for an hour.${
              isCurrent ? " This month counts up to now." : ""
            } Hours measured is how long berth was reading each app's containers.`}
          </p>

          {summary.deployments.length === 0 ? (
            <div className="rounded-lg border border-line bg-surface px-5 py-8 text-center">
              <p className="text-[14px] font-medium text-cream">{`No usage recorded in ${monthLabel(summary.month)}`}</p>
              <p className="mx-auto mt-1 max-w-md text-[13px] leading-6 text-muted">
                Berth records usage while apps run. Months before this feature was installed are empty.
              </p>
            </div>
          ) : (
            <div className="overflow-x-auto rounded-lg border border-line bg-surface">
              <table className="w-full text-left text-[13px]">
                <thead>
                  <tr className="text-[12px] text-muted">
                    <th className="px-5 py-2.5 font-medium">deployment</th>
                    <th className="whitespace-nowrap px-5 py-2.5 text-right font-medium">CPU-hours</th>
                    <th className="whitespace-nowrap px-5 py-2.5 text-right font-medium">GB-hours</th>
                    <th className="whitespace-nowrap px-5 py-2.5 text-right font-medium">hours measured</th>
                  </tr>
                </thead>
                <tbody>
                  {summary.deployments.map((d) => (
                    <tr key={d.deploymentId} className="border-t border-line">
                      <td className="px-5 py-2.5">
                        {d.removed ? (
                          <span className="text-muted">
                            <span className="data">{d.deploymentId}</span>
                            {" (removed)"}
                          </span>
                        ) : (
                          <Link href="/deployments" className="text-cream hover:underline">
                            <span className="data">{`${d.owner}/${d.repo}`}</span>
                            <span className="text-muted">{` · ${d.environment}`}</span>
                          </Link>
                        )}
                      </td>
                      <td className="data px-5 py-2.5 text-right tabular-nums text-body">{fmtHours(d.cpuHours)}</td>
                      <td className="data px-5 py-2.5 text-right tabular-nums text-body">{fmtHours(d.gbHours)}</td>
                      <td className="data px-5 py-2.5 text-right tabular-nums text-body">{fmtHours(d.measuredHours)}</td>
                    </tr>
                  ))}
                  <tr className="border-t border-line-strong font-medium">
                    <td className="px-5 py-2.5 text-cream">total</td>
                    <td className="data px-5 py-2.5 text-right tabular-nums text-cream">{fmtHours(summary.total.cpuHours)}</td>
                    <td className="data px-5 py-2.5 text-right tabular-nums text-cream">{fmtHours(summary.total.gbHours)}</td>
                    <td className="px-5 py-2.5" />
                  </tr>
                </tbody>
              </table>
            </div>
          )}
          {isAdmin && (
            <p className="text-[12px] text-muted">
              As an admin you also see usage of deployments that have since been removed.
            </p>
          )}
        </div>
      )}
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
