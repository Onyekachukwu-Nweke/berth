"use client";

import { useEffect, useMemo, useState } from "react";
import { Branch, ChevronDown } from "@/components/icons";
import { getRepoBranches } from "@/lib/branches";

// BranchSelect is the deploy bar's "which code": the repo's branches, read from
// GitHub, with the default branch first. Until a branch is picked the default
// branch is used, so the common case needs no choice at all.
export function BranchSelect({
  repo,
  defaultBranch,
  value,
  onChange,
  preferred,
  onSuggest,
}: {
  repo: string; // owner/name
  defaultBranch: string;
  value: string; // the picked branch, or "" for the default
  onChange: (branch: string) => void; // a choice the person made
  // Branches the chosen environment usually deploys from, best first. The
  // first one the repo has is offered through onSuggest; the parent ignores it
  // once the person has picked a branch themselves.
  preferred?: string[];
  onSuggest?: (branch: string) => void;
}) {
  const [open, setOpen] = useState(false);
  const [filter, setFilter] = useState("");
  const [state, setState] = useState<{ repo: string; branches: string[] } | null>(null);

  useEffect(() => {
    const ctrl = new AbortController();
    const [owner, name] = repo.split("/");
    getRepoBranches(owner, name, ctrl.signal).then((branches) => {
      if (!ctrl.signal.aborted) setState({ repo, branches });
    });
    return () => ctrl.abort();
  }, [repo]);

  const loading = state?.repo !== repo;
  const fetchedCount = loading ? 0 : (state?.branches.length ?? 0);
  // Default first, then the rest alphabetically. The default is always offered,
  // even when GitHub couldn't be read.
  const branches = useMemo(() => {
    const fetched = state?.repo === repo ? state.branches : [];
    const rest = fetched.filter((b) => b !== defaultBranch).sort((a, b) => a.localeCompare(b));
    return defaultBranch ? [defaultBranch, ...rest] : rest;
  }, [state, repo, defaultBranch]);
  // Suggest the environment's usual branch once the branches are known.
  const preferredKey = (preferred ?? []).join("\n");
  useEffect(() => {
    if (loading || !onSuggest || !preferredKey) return;
    const have = new Set(branches);
    const match = preferredKey.split("\n").find((b) => have.has(b));
    onSuggest(!match || match === defaultBranch ? "" : match);
    // onSuggest is a setter from the parent; branches/defaultBranch follow repo.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [loading, preferredKey, branches]);

  const q = filter.trim().toLowerCase();
  const shown = q ? branches.filter((b) => b.toLowerCase().includes(q)) : branches;
  const current = value || defaultBranch;
  const unreadable = !loading && fetchedCount === 0;

  return (
    <div className="relative w-full sm:w-auto">
      <button
        type="button"
        onClick={() => setOpen((o) => !o)}
        title={unreadable ? "Couldn't read this repo's branches from GitHub; deploying the default branch." : undefined}
        className="flex w-full items-center justify-between gap-2 rounded-md border border-line bg-surface px-3 py-2.5 text-[13px] transition-colors hover:border-line-strong focus:border-line-strong focus:outline-none sm:min-w-[11rem] sm:max-w-[16rem] sm:py-2"
      >
        <span className="flex min-w-0 items-center gap-1.5 text-cream">
          <Branch className="shrink-0 text-muted" />
          <span className="truncate">{current || "Choose a branch…"}</span>
        </span>
        <ChevronDown className={`shrink-0 text-muted transition-transform ${open ? "rotate-180" : ""}`} />
      </button>

      {open && (
        <>
          <div className="fixed inset-0 z-10" onClick={() => setOpen(false)} />
          <div className="absolute bottom-full left-0 right-0 z-20 mb-1 flex max-h-80 flex-col rounded-lg border border-line bg-surface shadow-xl sm:min-w-[16rem]">
            {branches.length > 8 && (
              <input
                autoFocus
                value={filter}
                onChange={(e) => setFilter(e.target.value)}
                placeholder="Filter branches…"
                className="m-1 rounded-md border border-line bg-bg px-2.5 py-1.5 text-[13px] text-cream outline-none placeholder:text-faint focus:border-line-strong"
              />
            )}
            <div className="overflow-y-auto py-1">
              {loading && <p className="px-3 py-2 text-[12px] text-muted">Reading branches from GitHub…</p>}
              {unreadable && (
                <p className="px-3 pb-1 pt-2 text-[12px] text-muted">Couldn&apos;t read the branches; only the default is offered.</p>
              )}
              {!loading && shown.length === 0 && <p className="px-3 py-2 text-[12px] text-muted">No branch matches.</p>}
              {shown.map((b) => (
                <button
                  key={b}
                  type="button"
                  onClick={() => {
                    onChange(b === defaultBranch ? "" : b);
                    setOpen(false);
                    setFilter("");
                  }}
                  className={`flex w-full items-center justify-between gap-3 px-3 py-2 text-left text-[13px] transition-colors ${
                    b === current ? "bg-surface-hover text-cream" : "text-body hover:bg-surface-hover hover:text-cream"
                  }`}
                >
                  <span className="truncate">{b}</span>
                  {b === defaultBranch && <span className="shrink-0 text-[11px] text-faint">default</span>}
                </button>
              ))}
            </div>
          </div>
        </>
      )}
    </div>
  );
}
