"use client";

import Link from "next/link";
import { useEffect, useMemo, useRef, useState } from "react";
import { Badge, type Tone } from "@/components/badge";
import { ServerAvatar } from "@/components/server-avatar";
import {
  ArrowRight,
  Branch,
  ChevronRight,
  Docker,
  GithubMark,
  Lock,
  Plus,
  Refresh,
  Search,
  Trash,
} from "@/components/icons";
import { AddServerForm } from "@/components/add-server-form";
import { OwnerDropdown } from "@/components/owner-dropdown";
import { ServerOptions } from "@/components/server-options";
import { ServerDomains, type DomainFormValue } from "@/components/server-domains";
import { BaseDomainPanel, type BaseDomainFormValue } from "@/components/base-domain";
import { TargetSelect, type Pick } from "@/components/target-select";
import { BranchSelect } from "@/components/branch-select";
import { suggestedBranches } from "@/lib/environments";
import { StreamLog } from "@/components/stream-log";
import { ConfirmAction } from "@/components/confirm-action";
import type { Source } from "@/lib/data";
import { clearCachedRepos, fetchRepos, readCachedRepos, writeCachedRepos } from "@/lib/repo-cache";
import { type DomainPreview, dnsConflicts, fetchDomainPreview, formatDomainPreview, previewKey } from "@/lib/domain-preview";
import { DnsPlan } from "@/components/domain-dns";
import type { Domain, ServerStatus, ServerView, SetupOption } from "@/lib/servers";

const statusTone: Record<ServerStatus, Tone> = {
  ready: "ok",
  setting_up: "warn",
  probed: "neutral",
  failed: "err",
};

// NewDeployment is two pages over one body of state: "repos" picks a source and
// a server to deploy to, "servers" lists the servers and, for admins, manages
// them (add, set up, harden, domains, remove). Developers only read servers.
export function NewDeployment({
  servers,
  account,
  mode,
  isAdmin,
}: {
  servers: ServerView[];
  account: string | null;
  mode: "repos" | "servers";
  isAdmin: boolean;
}) {
  // Repositories load in the browser from a 12 hour localStorage cache (keyed by
  // account), falling back to /api/repos on a miss. reposReady gates the empty
  // state so the list shows "loading" instead of "no repositories" while fetching.
  const [sources, setSources] = useState<Source[]>([]);
  const [reposReady, setReposReady] = useState(false);
  const [refreshing, setRefreshing] = useState(false);
  const [clearing, setClearing] = useState(false);
  const searchRef = useRef<HTMLInputElement>(null);
  const [query, setQuery] = useState("");
  const [source, setSource] = useState<string | null>(null);
  // The branch to deploy; "" means the repo's default branch. Until the person
  // picks one, it follows the chosen environment (production -> main, ...).
  const [branch, setBranch] = useState("");
  const [branchPicked, setBranchPicked] = useState(false);
  const [server, setServer] = useState<string | null>(null);
  // Where the picked source deploys: an environment (its server follows from
  // the access rules) or, for admins, any ready server.
  const [pick, setPick] = useState<Pick | null>(null);
  const [serverList, setServerList] = useState<ServerView[]>(servers);
  const view = mode;
  const [ownerFilter, setOwnerFilter] = useState<string | null>(null);
  const [visibility, setVisibility] = useState<"all" | "public" | "private">("all");
  const [container, setContainer] = useState<"all" | "compose" | "docker" | "none">("all");
  const [showAddServer, setShowAddServer] = useState(false);
  const [setupTarget, setSetupTarget] = useState<ServerView | null>(null);
  const [page, setPage] = useState(0);
  const [catalog, setCatalog] = useState<SetupOption[]>([]);
  const [applyTarget, setApplyTarget] = useState<{
    server: ServerView;
    desired: string[];
    params: Record<string, Record<string, string>>;
  } | null>(null);
  const [domainTarget, setDomainTarget] = useState<
    | { server: ServerView; mode: "add"; value: DomainFormValue }
    | { server: ServerView; mode: "remove"; host: string }
    | null
  >(null);
  // Confirmation gates: every server-touching action opens one of these first
  // and only fires (sets the matching *Target above, or runs the delete) once
  // the operator confirms. Nothing reaches a server unconfirmed.
  const [confirmSetup, setConfirmSetup] = useState<ServerView | null>(null);
  const [confirmApply, setConfirmApply] = useState<{
    server: ServerView;
    desired: string[];
    params: Record<string, Record<string, string>>;
  } | null>(null);
  const [confirmDomain, setConfirmDomain] = useState<
    | { server: ServerView; mode: "add"; value: DomainFormValue }
    | { server: ServerView; mode: "remove"; host: string }
    | null
  >(null);
  // The fetched add-domain preview (nginx config + script), keyed by the host it
  // was fetched for, so a stale preview is never shown and the effect never
  // resets state synchronously. data null means the fetch returned nothing.
  // Removing a domain needs no preview.
  const [previewState, setPreviewState] = useState<{ host: string; data: DomainPreview | null } | null>(null);
  const [confirmDelete, setConfirmDelete] = useState<ServerView | null>(null);
  // Switching a server's reverse proxy: confirm first, then stream the switch.
  const [confirmProxy, setConfirmProxy] = useState<{ server: ServerView; to: "nginx" | "traefik" } | null>(null);
  const [proxyTarget, setProxyTarget] = useState<{ server: ServerView; to: "nginx" | "traefik" } | null>(null);
  // Setting or removing a server's base domain: confirm first, then stream it.
  type BaseChange = { server: ServerView; mode: "set"; value: BaseDomainFormValue } | { server: ServerView; mode: "remove" };
  const [confirmBase, setConfirmBase] = useState<BaseChange | null>(null);
  const [baseTarget, setBaseTarget] = useState<BaseChange | null>(null);

  // Reloads the server list after a change the backend shapes itself (a base
  // domain adds and removes deployment addresses), keeping the current list if
  // the reload fails.
  async function reloadServers() {
    try {
      const resp = await fetch("/api/servers", { cache: "no-store" });
      if (resp.ok) setServerList((await resp.json()) as ServerView[]);
    } catch {
      // keep what is shown
    }
  }

  function setServerStatus(id: string, status: ServerStatus) {
    setServerList((prev) => prev.map((s) => (s.id === id ? { ...s, status } : s)));
  }

  // Resolves a hardening option id to its catalog display name for the apply
  // confirmation, falling back to the id when the catalog hasn't loaded.
  const optionName = (id: string) => catalog.find((o) => o.id === id)?.name ?? id;

  // After a successful apply, update the server's options AND append a change
  // event locally so the history timeline and undo stay current without a refetch.
  function recordApply(target: ServerView, desired: string[]) {
    const prev = target.options ?? [];
    const prevSet = new Set(prev);
    const desiredSet = new Set(desired);
    const added = desired.filter((id) => !prevSet.has(id));
    const removed = prev.filter((id) => !desiredSet.has(id));
    const event = { at: new Date().toISOString(), added, removed, status: "applied" };
    setServerList((list) =>
      list.map((s) =>
        s.id === target.id ? { ...s, options: desired, history: [...(s.history ?? []), event] } : s,
      ),
    );
  }

  // After a domain is added (or updated), reflect it locally so the list and the
  // www badge stay current without a refetch; re-adding the same host replaces it.
  function recordDomainAdd(target: ServerView, value: DomainFormValue) {
    const entry: Domain = {
      host: value.host,
      aliases: value.aliases,
      upstream: value.upstream,
      email: value.email || undefined,
      createdAt: new Date().toISOString(),
    };
    setServerList((list) =>
      list.map((s) =>
        s.id === target.id
          ? { ...s, domains: [...(s.domains ?? []).filter((d) => d.host !== entry.host), entry] }
          : s,
      ),
    );
  }

  function recordDomainRemove(target: ServerView, host: string) {
    setServerList((list) =>
      list.map((s) =>
        s.id === target.id ? { ...s, domains: (s.domains ?? []).filter((d) => d.host !== host) } : s,
      ),
    );
  }

  // Removes the server: destroys its keychain secrets (berth key + any
  // retained root password) on the backend, then drops it from the list. Only
  // ever called from the confirmation gate. Clears the selection if it was this
  // server so the deploy bar doesn't point at a server that no longer exists.
  async function deleteServer(target: ServerView) {
    try {
      await fetch(`/api/servers/${target.id}`, { method: "DELETE" });
    } catch {
      // best effort; the list still drops it so the operator isn't stuck
    }
    setServerList((list) => list.filter((s) => s.id !== target.id));
    setServer((cur) => (cur === target.id ? null : cur));
  }

  // Load repositories on mount: serve a fresh cache instantly, otherwise fetch
  // and cache. Re-runs if the connected account changes (cache is per account).
  useEffect(() => {
    let active = true;
    async function load() {
      if (!account) {
        if (active) {
          setSources([]);
          setReposReady(true);
        }
        return;
      }
      const cached = readCachedRepos(account);
      if (cached) {
        if (active) {
          setSources(cached.repos);
          setReposReady(true);
        }
        return;
      }
      try {
        const repos = await fetchRepos();
        if (!active) return;
        setSources(repos);
        writeCachedRepos(account, repos);
      } catch {
        // a failed first load leaves an honest empty state, not fabricated repos
      } finally {
        if (active) setReposReady(true);
      }
    }
    void load();
    return () => {
      active = false;
    };
  }, [account]);

  // The refresh button forces a fresh listing past the cache, for when the user
  // has created a repository or been granted access to a new one. A failed
  // refresh keeps the current list rather than blanking it.
  async function refreshRepos() {
    if (!account || refreshing) return;
    setRefreshing(true);
    try {
      const repos = await fetchRepos();
      setSources(repos);
      writeCachedRepos(account, repos);
    } catch {
      // keep the current list
    } finally {
      setRefreshing(false);
    }
  }

  // The clear cache button purges the stored repository cache and reloads the
  // list from GitHub, for when the cached listing is stale or wrong. Unlike
  // refresh, it reloads from scratch (the list blanks to its loading state) so
  // the cleared, refilled result is visibly fresh, then re-caches it.
  async function clearCache() {
    if (!account || clearing) return;
    setClearing(true);
    clearCachedRepos();
    setReposReady(false);
    setSources([]);
    try {
      const repos = await fetchRepos();
      setSources(repos);
      writeCachedRepos(account, repos);
    } catch {
      // leave the list empty; the next load will retry
    } finally {
      setReposReady(true);
      setClearing(false);
    }
  }

  // The hardening catalog (id/name/description) for the per-server toggles.
  useEffect(() => {
    let active = true;
    fetch("/api/servers/options")
      .then((r) => r.json())
      .then((o) => {
        if (active) setCatalog(o as SetupOption[]);
      })
      .catch(() => {});
    return () => {
      active = false;
    };
  }, []);

  // When the add-domain gate opens, fetch the exact nginx config + script the
  // backend would write, so the operator sees precisely what will run before
  // anything touches the server. Removing a domain needs no preview.
  useEffect(() => {
    if (!confirmDomain || confirmDomain.mode !== "add") return;
    const host = previewKey(confirmDomain.value);
    const ctrl = new AbortController();
    fetchDomainPreview(confirmDomain.value, confirmDomain.server.id, ctrl.signal)
      .then((res) => {
        if (!ctrl.signal.aborted) setPreviewState({ host, data: "error" in res ? null : res });
      })
      .catch(() => {
        if (!ctrl.signal.aborted) setPreviewState({ host, data: null });
      });
    return () => ctrl.abort();
  }, [confirmDomain]);

  // Derived preview for the open add-domain gate: the data when it is for the
  // current host, and a loading flag while this host's fetch is still pending.
  const addHost = confirmDomain?.mode === "add" ? previewKey(confirmDomain.value) : null;
  const domainPreview = addHost !== null && previewState?.host === addHost ? previewState.data : null;
  const domainPreviewLoading = addHost !== null && previewState?.host !== addHost;

  // ⌘K / ctrl-K or "/" focuses the filter.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const typing = e.target instanceof HTMLElement && /^(INPUT|TEXTAREA|SELECT)$/.test(e.target.tagName);
      if (((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") || (e.key === "/" && !typing)) {
        e.preventDefault();
        searchRef.current?.focus();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  const q = query.trim().toLowerCase();
  // Distinct repo owners (account + organizations) for the owner dropdown.
  const owners = useMemo(() => Array.from(new Set(sources.map((s) => s.owner))).sort(), [sources]);
  const filteredSources = useMemo(() => {
    let list = sources;
    if (ownerFilter) list = list.filter((s) => s.owner === ownerFilter);
    if (visibility !== "all") list = list.filter((s) => (visibility === "private" ? s.private : !s.private));
    if (container !== "all") list = list.filter((s) => (s.kind ?? "none") === container);
    if (q) list = list.filter((s) => `${s.name} ${s.language}`.toLowerCase().includes(q));
    return list;
  }, [sources, q, ownerFilter, visibility, container]);
  // Repo lists can be large (hundreds), so paginate the sources client-side.
  // The page resets to 0 in the search handler whenever the filter changes.
  const SOURCES_PER_PAGE = 8;
  const pageCount = Math.max(1, Math.ceil(filteredSources.length / SOURCES_PER_PAGE));
  const safePage = Math.min(page, pageCount - 1);
  const pagedSources = filteredSources.slice(
    safePage * SOURCES_PER_PAGE,
    safePage * SOURCES_PER_PAGE + SOURCES_PER_PAGE,
  );

  const filteredServers = useMemo(
    () => (q ? serverList.filter((s) => `${s.name} ${s.ip} ${s.specs.os}`.toLowerCase().includes(q)) : serverList),
    [serverList, q],
  );

  const ready = Boolean(source && pick);
  // Branch comes from the picked source so the configure page does not need to
  // fetch the full repo listing again just to find it. Without it the configure
  // page would hit the slowest call in the app on every navigation.
  const pickedBranch = useMemo(
    () => sources.find((s) => `${s.owner}/${s.name}` === source)?.branch ?? "",
    [sources, source],
  );
  const deployBranch = branch || pickedBranch;
  const configureHref =
    ready && pick
      ? `/configure?repo=${encodeURIComponent(source as string)}&branch=${encodeURIComponent(deployBranch)}&server=${encodeURIComponent(pick.serverId)}${
          pick.environment ? `&environment=${encodeURIComponent(pick.environment)}` : ""
        }`
      : "#";

  return (
    <>
    <div className="mt-6 flex flex-1 flex-col">
      {/* filter */}
      <label className="mb-4 flex items-center gap-2.5 rounded-md border border-line bg-surface px-3 py-2 transition-colors focus-within:border-line-strong">
        <Search className="text-muted" />
        <input
          ref={searchRef}
          value={query}
          onChange={(e) => {
            setQuery(e.target.value);
            setPage(0);
          }}
          placeholder={view === "repos" ? "Filter repositories…" : "Filter servers…"}
          className="flex-1 bg-transparent text-[13px] text-cream placeholder:text-muted focus:outline-none"
        />
        <kbd className="rounded border border-line bg-surface-2 px-1.5 py-0.5 text-[11px] text-muted">/</kbd>
      </label>

      {/* active view */}
      <div className="flex flex-1 flex-col">
        {view === "repos" && (
        <section className="flex flex-col rounded-lg border border-line bg-surface">
          <div className="flex items-center justify-between border-b border-line px-5 py-4">
            <span className="flex items-center gap-2">
              <span className="label">sources</span>
              <span className="rounded border border-line px-1.5 py-0.5 text-[11px] text-muted">
                {String(filteredSources.length).padStart(2, "0")}
              </span>
            </span>
            <span className="flex items-center gap-4">
              <button
                onClick={clearCache}
                disabled={clearing || refreshing || !account}
                className="flex items-center gap-1.5 text-[12px] text-muted transition-colors hover:text-cream disabled:opacity-60"
              >
                <Trash /> {clearing ? "clearing…" : "clear cache"}
              </button>
              <button
                onClick={refreshRepos}
                disabled={refreshing || clearing || !account}
                className="flex items-center gap-1.5 text-[12px] text-cream transition-colors hover:text-cream disabled:opacity-60"
              >
                <Refresh className={refreshing ? "animate-spin" : ""} /> {refreshing ? "refreshing…" : "refresh"}
              </button>
            </span>
          </div>

          <div className="flex items-center justify-between border-b border-line px-5 py-3 text-[13px]">
            <div className="flex items-center gap-2">
              <span className="flex items-center gap-2 rounded-md border border-line bg-surface-2 px-2.5 py-1.5 text-muted">
                <GithubMark />{" "}github
              </span>
              <span className="text-faint">›</span>
              <OwnerDropdown
                owners={owners}
                value={ownerFilter}
                account={account}
                onChange={(o) => {
                  setOwnerFilter(o);
                  setPage(0);
                }}
              />
            </div>
            <span className="text-muted">↳ {filteredSources.length} visible</span>
          </div>

          <div className="flex flex-wrap items-center gap-x-8 gap-y-3 border-b border-line px-5 py-4">
            <span className="flex items-center gap-3">
              <span className="text-[12px] font-medium text-muted">visibility</span>
              <FilterChips
                value={visibility}
                onChange={(v) => {
                  setVisibility(v);
                  setPage(0);
                }}
                options={[
                  { v: "all", label: "all" },
                  { v: "public", label: "public" },
                  { v: "private", label: "private" },
                ]}
              />
            </span>
            <span className="flex items-center gap-3">
              <span className="text-[12px] font-medium text-muted">container</span>
              <FilterChips
                value={container}
                onChange={(v) => {
                  setContainer(v);
                  setPage(0);
                }}
                options={[
                  { v: "all", label: "all" },
                  { v: "compose", label: "compose" },
                  { v: "docker", label: "docker" },
                  { v: "none", label: "non-docker" },
                ]}
              />
            </span>
          </div>

          <ul className="flex-1">
            {pagedSources.map((s) => {
              const full = `${s.owner}/${s.name}`;
              const active = source === full;
              return (
                <li
                  key={full}
                  className={`flex items-center gap-3 px-5 transition-colors ${
                    active ? "bg-surface-hover" : "hover:bg-surface-hover"
                  }`}
                >
                  <div className="min-w-0 flex-1 py-3.5">
                    <a
                      href={`https://github.com/${full}`}
                      target="_blank"
                      rel="noopener noreferrer"
                      title={`open ${full} on GitHub`}
                      className="inline-flex items-center gap-2 text-[15px] font-medium text-cream transition-colors hover:text-cream hover:underline"
                    >
                      {s.name}
                      {s.private && <Lock className="text-muted" />}
                      {s.hasDocker && (
                        <span title="has a Dockerfile or Compose file">
                          <Docker className="text-[#2496ED]" />
                        </span>
                      )}
                    </a>
                    <span className="mt-1 flex items-center gap-2 text-[12px] text-muted">
                      <Branch className={s.branchAccent ? "text-cream" : "text-muted"} />
                      <span className={s.branchAccent ? "text-cream" : ""}>{s.branch}</span>
                      <span className="text-faint">·</span>
                      {s.updated}
                      <span className="text-faint">·</span>
                      {s.language}
                      {s.loc && (
                        <>
                          <span className="text-faint">·</span>
                          {s.loc}
                        </>
                      )}
                      {!s.hasDocker && (
                        <>
                          <span className="text-faint">·</span>
                          <Link
                            href={`/templates?repo=${encodeURIComponent(full)}&branch=${encodeURIComponent(s.branch)}`}
                            className="text-blue hover:underline"
                          >
                            Add Docker setup
                          </Link>
                        </>
                      )}
                    </span>
                  </div>
                  <button
                    onClick={() => {
                      setSource(full);
                      setPick(null);
                      setBranch("");
                      setBranchPicked(false);
                    }}
                    className={`flex shrink-0 items-center gap-1.5 rounded-md border px-3 py-1.5 text-[12px] transition-colors ${
                      active
                        ? "border-line-strong bg-surface-hover text-cream"
                        : "border-line text-muted hover:border-line-strong hover:text-cream"
                    }`}
                  >
                    {active ? (
                      <>
                        selected <ArrowRight className="text-cream" />
                      </>
                    ) : (
                      "select"
                    )}
                  </button>
                </li>
              );
            })}
            {filteredSources.length === 0 && (
              <li className="px-5 py-8 text-center text-[13px] text-muted">
                {!account ? (
                  <>
                    sign in to list your repositories.{" "}
                    <Link href="/login" className="text-cream hover:text-cream">
                      sign in →
                    </Link>
                  </>
                ) : !reposReady ? (
                  <>loading repositories…</>
                ) : q ? (
                  <>no sources match “{query}”.</>
                ) : (
                  <>
                    no repositories yet. you see the repos you can reach on GitHub that berth is installed on;
                    ask an admin if one is missing.
                  </>
                )}
              </li>
            )}
          </ul>

          {pageCount > 1 && (
            <div className="flex items-center justify-between border-t border-line px-5 py-3 text-[12px]">
              <button
                onClick={() => setPage((p) => Math.max(0, p - 1))}
                disabled={safePage === 0}
                className="rounded-md border border-line px-2.5 py-1 text-muted transition-colors hover:text-cream disabled:opacity-40"
              >
                ‹ prev
              </button>
              <span className="text-muted">
                page {safePage + 1} of {pageCount}
              </span>
              <button
                onClick={() => setPage((p) => Math.min(pageCount - 1, p + 1))}
                disabled={safePage >= pageCount - 1}
                className="rounded-md border border-line px-2.5 py-1 text-muted transition-colors hover:text-cream disabled:opacity-40"
              >
                next ›
              </button>
            </div>
          )}
        </section>
        )}

        {view === "servers" && (
        <section className="flex flex-col rounded-lg border border-line bg-surface">
          <div className="flex items-center justify-between border-b border-line px-5 py-4">
            <span className="flex items-center gap-2">
              <span className="label">servers</span>
              <span className="rounded border border-line px-1.5 py-0.5 text-[11px] text-muted">
                {String(filteredServers.length).padStart(2, "0")}
              </span>
            </span>
          </div>

          <ul className="flex flex-1 flex-col gap-3 p-4">
            {filteredServers.map((s) => {
              const active = server === s.id;
              const ramGB = s.specs.memoryMB ? `${Math.round(s.specs.memoryMB / 1024)} gb` : "-";
              return (
                <li
                  key={s.id}
                  className={`rounded-lg border bg-surface-2 transition-colors ${
                    active ? "border-line-strong" : "border-line hover:border-line-strong"
                  }`}
                >
                  <div className="flex items-center gap-4 px-4 py-3.5">
                    <button
                      onClick={() => setServer(active ? null : s.id)}
                      aria-expanded={active}
                      className="flex flex-1 items-center gap-4 text-left"
                    >
                      <ChevronRight
                        className={`shrink-0 text-muted transition-transform ${active ? "rotate-90" : ""}`}
                      />
                      <ServerAvatar seed={s.name} />
                      <div className="flex-1">
                        <span className="flex items-center gap-2.5 text-[15px] font-medium text-cream">
                          {s.name}
                          <Badge tone={statusTone[s.status]} dot>
                            {s.status.replace("_", " ")}
                          </Badge>
                          {s.proxy === "traefik" && <Badge tone="info">traefik</Badge>}
                        </span>
                        <span className="mt-1 block text-[12px] text-muted">
                          {s.ip} · {s.specs.os || "unknown os"} · {s.specs.cpuCores || "-"} vcpu · {ramGB} ·{" "}
                          {s.specs.diskGB ? `${s.specs.diskGB} gb disk` : "-"}
                        </span>
                      </div>
                    </button>
                    {s.status === "ready" ? (
                      <span className="text-[12px] text-ok">Ready</span>
                    ) : !isAdmin ? (
                      <span className="text-[12px] text-muted">{s.status === "setting_up" ? "Setting up" : "Not ready"}</span>
                    ) : (
                      <button
                        onClick={() => setConfirmSetup(s)}
                        disabled={s.status === "setting_up"}
                        className="rounded-md border border-line-strong px-3 py-1.5 text-[12px] text-cream transition-colors hover:bg-surface-hover disabled:opacity-50"
                      >
                        {s.status === "failed" ? "retry setup" : s.status === "setting_up" ? "setting up…" : "set up"}
                      </button>
                    )}
                    {isAdmin && (
                    <button
                      onClick={() => setConfirmDelete(s)}
                      disabled={s.status === "setting_up"}
                      title={`remove ${s.name} from berth`}
                      aria-label={`remove ${s.name}`}
                      className="shrink-0 rounded-md border border-line px-2.5 py-1.5 text-[12px] text-muted transition-colors hover:border-err/50 hover:text-err disabled:opacity-50"
                    >
                      <Trash />
                    </button>
                    )}
                  </div>
                  {isAdmin && active && s.status === "ready" && (
                    <>
                      <ProxyPicker server={s} onSwitch={(to) => setConfirmProxy({ server: s, to })} />
                      <BaseDomainPanel
                        key={`base:${s.baseDomain?.name ?? ""}`}
                        server={s}
                        onSet={(value) => setConfirmBase({ server: s, mode: "set", value })}
                        onRemove={() => setConfirmBase({ server: s, mode: "remove" })}
                      />
                      <ServerDomains
                        key={`dom:${(s.domains ?? []).map((d) => d.host).join(",")}`}
                        server={s}
                        onAdd={(value) => setConfirmDomain({ server: s, mode: "add", value })}
                        onRemove={(host) => setConfirmDomain({ server: s, mode: "remove", host })}
                      />
                      <ServerOptions
                        key={`${s.id}:${(s.options ?? []).join(",")}`}
                        server={s}
                        catalog={catalog}
                        onApply={(desired, params) => setConfirmApply({ server: s, desired, params })}
                      />
                    </>
                  )}
                </li>
              );
            })}

            {/* Adding a server needs its ip + root password (to bootstrap it).
                Once a server is selected, that's irrelevant, deploys use its SSH
                key, so the onboarding fields are hidden. */}
            {isAdmin && !server && (
              <li>
                {showAddServer ? (
                  <AddServerForm
                    onAdded={(srv) => {
                      setServerList((prev) => [...prev, srv]);
                      setShowAddServer(false);
                    }}
                    onCancel={() => setShowAddServer(false)}
                  />
                ) : (
                  <button
                    onClick={() => setShowAddServer(true)}
                    className="flex w-full items-center justify-center gap-2 rounded-lg border border-dashed border-line-strong px-4 py-4 text-[13px] text-muted transition-colors hover:border-line-strong hover:text-cream"
                  >
                    <Plus />{" "}add a server (ip + root password)
                  </button>
                )}
              </li>
            )}
          </ul>
        </section>
        )}
      </div>

      {/* deploy bar: pick a target server, then head to the deployment page */}
      {source && (
        <div className="sticky bottom-4 mt-5 flex flex-col gap-3 rounded-lg border border-line-strong bg-surface-2 px-4 py-3 shadow-[0_12px_40px_-12px_rgba(0,0,0,0.6)] sm:flex-row sm:items-center sm:justify-between">
          <span className="flex min-w-0 items-center gap-2 text-[14px] text-cream">
            <span className="shrink-0 text-muted">Deploy</span>
            <span className="truncate">{source}</span>
          </span>
          <div className="flex w-full flex-col gap-3 sm:w-auto sm:flex-row sm:items-center">
            <BranchSelect
              key={`branch:${source}`}
              repo={source}
              defaultBranch={pickedBranch}
              value={branch}
              onChange={(b) => {
                setBranch(b);
                setBranchPicked(true);
              }}
              preferred={pick?.environment ? suggestedBranches(pick.environment) : undefined}
              onSuggest={(b) => {
                if (!branchPicked) setBranch(b);
              }}
            />
            <TargetSelect key={source} repo={source} servers={serverList} isAdmin={isAdmin} value={pick} onChange={setPick} />
            <Link
              href={configureHref}
              aria-disabled={!ready}
              tabIndex={ready ? 0 : -1}
              className={`flex items-center justify-center gap-2 rounded-md px-4 py-2.5 text-[13px] font-semibold transition-opacity sm:py-2 ${
                ready
                  ? "bg-cream text-bg hover:opacity-90"
                  : "pointer-events-none border border-line text-muted opacity-50"
              }`}
            >
              Continue <ArrowRight />
            </Link>
          </div>
        </div>
      )}

    </div>

    {confirmProxy && (
      <ConfirmAction
        title={`Switch ${confirmProxy.server.name} to ${confirmProxy.to === "traefik" ? "Traefik" : "nginx"}`}
        subtitle={confirmProxy.server.ip}
        summary={
          <>
            {confirmProxy.to === "traefik"
              ? "Traefik replaces nginx in front of this server's domains. It runs as a container on ports 80 and 443 and issues its own Let's Encrypt certificates, so each domain must still point at this server."
              : "nginx takes over this server's domains again. Traefik is stopped and each domain gets its nginx site and certificate back."}{" "}
            {(confirmProxy.server.domains ?? []).length > 0
              ? `${(confirmProxy.server.domains ?? []).length} domain(s) move across; expect a short blip while the proxy changes.`
              : "The server has no domains yet."}
          </>
        }
        steps={
          confirmProxy.to === "traefik"
            ? [
                "stop and disable nginx so ports 80 and 443 are free",
                "write /etc/mountabo/traefik/traefik.yml (entry points, Let's Encrypt resolver)",
                "start the mountabo-traefik container (host network, restarts with the server)",
                ...(confirmProxy.server.domains ?? []).map((d) =>
                  d.base
                    ? `route ${d.host} to 127.0.0.1:${d.upstream} with the base domain's certificate`
                    : d.host.startsWith("*.")
                    ? `route ${d.host} to 127.0.0.1:${d.upstream} with its wildcard certificate`
                    : `route ${d.host} to 127.0.0.1:${d.upstream} and wait for its certificate`,
                ),
              ]
            : [
                "stop and remove the mountabo-traefik container",
                "re-enable nginx",
                ...(confirmProxy.server.domains ?? []).map((d) =>
                  d.base
                    ? `write the nginx site for ${d.host} with the base domain's certificate`
                    : d.host.startsWith("*.")
                    ? `write the nginx site for ${d.host} with its wildcard certificate`
                    : `write the nginx site for ${d.host} and obtain its certificate`,
                ),
              ]
        }
        confirmLabel={`Switch to ${confirmProxy.to === "traefik" ? "Traefik" : "nginx"}`}
        onConfirm={() => {
          setProxyTarget(confirmProxy);
          setConfirmProxy(null);
        }}
        onCancel={() => setConfirmProxy(null)}
      />
    )}

    {confirmBase && (
      <ConfirmAction
        title={
          confirmBase.mode === "set"
            ? `Give ${confirmBase.server.name} the base domain *.${confirmBase.value.name}`
            : `Remove ${confirmBase.server.name}'s base domain`
        }
        subtitle={confirmBase.server.ip}
        summary={
          confirmBase.mode === "set" ? (
            <>
              Every deployment on this server gets an address like{" "}
              <span className="text-cream">https://shop-dev.{confirmBase.value.name}</span>, now and whenever one is
              deployed. Berth writes the DNS record and the certificate&apos;s challenge with the connected zone&apos;s token,
              which stays in Berth; only the certificate goes to the server. It takes a minute or two.
            </>
          ) : (
            <>
              The deployments&apos; automatic addresses stop working, and the wildcard certificate and DNS record are
              removed. Custom domains are not touched.
            </>
          )
        }
        steps={
          confirmBase.mode === "set"
            ? [
                `point *.${confirmBase.value.name} at ${confirmBase.server.ip} in its connected DNS zone`,
                `obtain a wildcard certificate for *.${confirmBase.value.name} from Let's Encrypt${confirmBase.value.staging ? " staging" : ""} over DNS`,
                `install it in /etc/mountabo/certs/${confirmBase.value.name} (root only)`,
                "serve each deployment on this server at https://<repo>-<environment>." + confirmBase.value.name,
              ]
            : [
                ...(confirmBase.server.domains ?? []).filter((d) => d.base).map((d) => `stop serving ${d.host}`),
                `delete the certificate and the DNS record for *.${confirmBase.server.baseDomain?.name ?? ""}`,
              ]
        }
        confirmLabel={confirmBase.mode === "set" ? "Set base domain" : "Remove base domain"}
        onConfirm={() => {
          setBaseTarget(confirmBase);
          setConfirmBase(null);
        }}
        onCancel={() => setConfirmBase(null)}
      />
    )}

    {baseTarget && (
      <StreamLog
        title={
          baseTarget.mode === "set"
            ? `setting *.${baseTarget.value.name} on ${baseTarget.server.name}`
            : `removing ${baseTarget.server.name}'s base domain`
        }
        subtitle={baseTarget.server.ip}
        timezone={baseTarget.server.timezone}
        url={`/api/servers/${baseTarget.server.id}/base-domain${baseTarget.mode === "remove" ? "/remove" : ""}`}
        body={baseTarget.mode === "set" ? baseTarget.value : {}}
        onDone={() => void reloadServers()}
        onClose={() => setBaseTarget(null)}
      />
    )}

    {proxyTarget && (
      <StreamLog
        title={`switching ${proxyTarget.server.name} to ${proxyTarget.to}`}
        subtitle={proxyTarget.server.ip}
        timezone={proxyTarget.server.timezone}
        url={`/api/servers/${proxyTarget.server.id}/proxy?to=${proxyTarget.to}`}
        onDone={(ok) => {
          if (ok)
            setServerList((list) =>
              list.map((x) => (x.id === proxyTarget.server.id ? { ...x, proxy: proxyTarget.to } : x)),
            );
        }}
        onClose={() => setProxyTarget(null)}
      />
    )}

    {setupTarget && (
      <StreamLog
        title={`setting up ${setupTarget.name}`}
        subtitle={setupTarget.ip}
        timezone={setupTarget.timezone}
        url={`/api/servers/${setupTarget.id}/setup`}
        onDone={(ok) => setServerStatus(setupTarget.id, ok ? "ready" : "failed")}
        onClose={() => setSetupTarget(null)}
      />
    )}
    {applyTarget && (
      <StreamLog
        title={`applying settings to ${applyTarget.server.name}`}
        subtitle={applyTarget.server.ip}
        timezone={applyTarget.server.timezone}
        url={applyUrl(applyTarget.server.id, applyTarget.desired, applyTarget.params)}
        onDone={(ok) => {
          if (ok) recordApply(applyTarget.server, applyTarget.desired);
        }}
        onClose={() => setApplyTarget(null)}
      />
    )}
    {domainTarget && (
      <StreamLog
        title={
          domainTarget.mode === "add"
            ? `adding ${domainTarget.value.host}`
            : `removing ${domainTarget.host}`
        }
        subtitle={domainTarget.server.ip}
        timezone={domainTarget.server.timezone}
        url={
          domainTarget.mode === "add"
            ? addDomainUrl(domainTarget.server.id, domainTarget.value)
            : removeDomainUrl(domainTarget.server.id, domainTarget.host)
        }
        onDone={(ok) => {
          if (!ok) return;
          if (domainTarget.mode === "add") recordDomainAdd(domainTarget.server, domainTarget.value);
          else recordDomainRemove(domainTarget.server, domainTarget.host);
        }}
        onClose={() => setDomainTarget(null)}
      />
    )}

    {/* Confirmation gates: each opens before the matching action runs, and only
        a confirm sets the *Target (or runs the delete) that touches the server. */}
    {confirmSetup && (
      <ConfirmAction
        title={`set up ${confirmSetup.name}`}
        subtitle={confirmSetup.ip}
        summary={
          <>
            berth will connect to <span className="text-cream">{confirmSetup.ip}</span>{" "}as root once
            and prepare it for deployments. it creates an unprivileged{" "}
            <span className="text-cream">berth</span>{" "}user, generates and installs a dedicated
            ed25519 SSH key, and applies the base hardening. you can add or remove hardening later.
            nothing runs until you confirm.
          </>
        }
        steps={[
          "connect to the server as root over SSH using the password you provided",
          "create the unprivileged berth user with sudo and a locked password",
          "generate an ed25519 SSH key and install its public key for the berth user",
          "store the private key encrypted in Berth's vault; the server only gets the public half in authorized_keys",
          "apply the base hardening and confirm berth can log in with the new key",
        ]}
        confirmLabel={confirmSetup.status === "failed" ? "retry setup" : "set up server"}
        onConfirm={() => {
          setSetupTarget(confirmSetup);
          setConfirmSetup(null);
        }}
        onCancel={() => setConfirmSetup(null)}
      />
    )}

    {confirmApply && (
      <ConfirmAction
        title={`apply settings to ${confirmApply.server.name}`}
        subtitle={confirmApply.server.ip}
        summary={(() => {
          const prev = new Set(confirmApply.server.options ?? []);
          const desired = new Set(confirmApply.desired);
          const added = confirmApply.desired.filter((id) => !prev.has(id));
          const removed = (confirmApply.server.options ?? []).filter((id) => !desired.has(id));
          return (
            <>
              berth will connect to <span className="text-cream">{confirmApply.server.name}</span>{" "}as
              the berth user (with sudo) and change its hardening:{" "}
              {added.length > 0 && (
                <span className="text-cream">install {added.map(optionName).join(", ")}</span>
              )}
              {added.length > 0 && removed.length > 0 && ", "}
              {removed.length > 0 && (
                <span className="text-muted">remove {removed.map(optionName).join(", ")}</span>
              )}
              {added.length === 0 && removed.length === 0 && "no changes"}. nothing runs until you
              confirm.
            </>
          );
        })()}
        steps={(() => {
          const prev = new Set(confirmApply.server.options ?? []);
          const desired = new Set(confirmApply.desired);
          const added = confirmApply.desired.filter((id) => !prev.has(id));
          const removed = (confirmApply.server.options ?? []).filter((id) => !desired.has(id));
          const lines = ["connect to the server as the berth user over SSH (with sudo)"];
          for (const id of added) lines.push(`install and enable: ${optionName(id)}`);
          for (const id of removed) lines.push(`disable and remove: ${optionName(id)}`);
          return lines;
        })()}
        confirmLabel="apply settings"
        onConfirm={() => {
          setApplyTarget(confirmApply);
          setConfirmApply(null);
        }}
        onCancel={() => setConfirmApply(null)}
      />
    )}

    {confirmDomain && confirmDomain.mode === "add" && (
      <ConfirmAction
        title={`add ${confirmDomain.value.host}`}
        subtitle={confirmDomain.server.ip}
        summary={
          <>
            berth will configure <span className="text-cream">{confirmDomain.server.name}</span>{" "}to
            front <span className="text-cream">{confirmDomain.value.host}</span>{" "}on https, proxying to
            your app on port <span className="text-cream">{confirmDomain.value.upstream}</span>. it
            {confirmDomain.server.proxy === "traefik" ? "routes it through Traefik, which obtains" : "installs nginx if needed, writes the vhost below, and obtains"}{" "}a Let&apos;s Encrypt
            {confirmDomain.value.host.startsWith("*.") ? " wildcard certificate over DNS" : " certificate over http"}. nothing runs until you confirm.
            {!domainPreviewLoading && (
              <DnsPlan
                steps={domainPreview?.dns}
                ip={confirmDomain.server.ip}
                isAdmin={isAdmin}
                replace={Boolean(confirmDomain.value.replaceDns)}
                onReplace={(replaceDns) => setConfirmDomain({ ...confirmDomain, value: { ...confirmDomain.value, replaceDns } })}
              />
            )}
          </>
        }
        blocked={dnsConflicts(domainPreview).length > 0}
        loading={domainPreviewLoading}
        steps={
          domainPreview
            ? formatDomainPreview(domainPreview)
            : domainPreviewLoading
              ? undefined
              : [
                  "connect to the server as the berth user over SSH (with sudo)",
                  "install nginx if it is not already present",
                  `write the nginx vhost for ${confirmDomain.value.host}`,
                  confirmDomain.value.host.startsWith("*.")
                    ? "obtain a Let's Encrypt wildcard certificate over DNS and install it"
                    : "obtain a Let's Encrypt certificate over http and enable https",
                  "reload nginx so the domain serves over https",
                ]
        }
        confirmLabel={`add ${confirmDomain.value.host}`}
        onConfirm={() => {
          setDomainTarget(confirmDomain);
          setConfirmDomain(null);
        }}
        onCancel={() => setConfirmDomain(null)}
      />
    )}

    {confirmDomain && confirmDomain.mode === "remove" && (
      <ConfirmAction
        title={`remove ${confirmDomain.host}`}
        subtitle={confirmDomain.server.ip}
        destructive
        summary={
          <>
            berth will stop fronting <span className="text-cream">{confirmDomain.host}</span> on{" "}
            <span className="text-cream">{confirmDomain.server.name}</span>: it removes the nginx vhost
            and its certificate, then reloads nginx. your app keeps running on its local port. nothing
            runs until you confirm.
          </>
        }
        steps={[
          "connect to the server as the berth user over SSH (with sudo)",
          `remove the nginx vhost for ${confirmDomain.host}`,
          "delete the Let's Encrypt certificate for the domain",
          "reload nginx so it stops serving the domain",
        ]}
        confirmLabel="remove domain"
        onConfirm={() => {
          setDomainTarget(confirmDomain);
          setConfirmDomain(null);
        }}
        onCancel={() => setConfirmDomain(null)}
      />
    )}

    {confirmDelete && (
      <ConfirmAction
        title={`remove ${confirmDelete.name}`}
        subtitle={confirmDelete.ip}
        destructive
        summary={
          <>
            berth will remove <span className="text-cream">{confirmDelete.name}</span>{" "}from berth
            and destroy its stored secrets. this revokes berth&apos;s access to the server. it does
            not stop or delete anything already deployed on the server itself. this cannot be undone.
          </>
        }
        steps={[
          "delete the server's berth key from the vault",
          "delete any retained root password for the server from the vault",
          "delete the server from berth's records, along with its domains and history",
        ]}
        confirmLabel="remove server"
        onConfirm={() => {
          void deleteServer(confirmDelete);
          setConfirmDelete(null);
        }}
        onCancel={() => setConfirmDelete(null)}
      />
    )}
    </>
  );
}

// Builds the add-domain SSE URL: ?host=&upstream=&aliases=&email=&staging=.
function addDomainUrl(serverId: string, v: DomainFormValue): string {
  const qs = new URLSearchParams();
  qs.set("host", v.host);
  if (v.upstream) qs.set("upstream", v.upstream);
  if (v.aliases.length) qs.set("aliases", v.aliases.join(","));
  if (v.email) qs.set("email", v.email);
  if (v.staging) qs.set("staging", "1");
  if (v.replaceDns) qs.set("replaceDns", "1");
  return `/api/servers/${serverId}/domains/add?${qs.toString()}`;
}

function removeDomainUrl(serverId: string, host: string): string {
  return `/api/servers/${serverId}/domains/remove?host=${encodeURIComponent(host)}`;
}

// Builds the apply-options SSE URL: ?set=<ids>&param.<id>.<key>=<value>.
function applyUrl(
  serverId: string,
  desired: string[],
  params: Record<string, Record<string, string>>,
): string {
  const qs = new URLSearchParams();
  qs.set("set", desired.join(","));
  for (const [optId, kv] of Object.entries(params)) {
    for (const [key, val] of Object.entries(kv)) {
      qs.set(`param.${optId}.${key}`, val);
    }
  }
  return `/api/servers/${serverId}/options?${qs.toString()}`;
}

// FilterChips is a segmented control: one active value out of a few, in a
// bordered track so the options read clearly and the active one stands out.
function FilterChips<T extends string>({
  value,
  onChange,
  options,
}: {
  value: T;
  onChange: (v: T) => void;
  options: { v: T; label: string }[];
}) {
  return (
    <span className="inline-flex items-center gap-1 rounded-lg border border-line bg-surface p-1">
      {options.map((o) => (
        <button
          key={o.v}
          onClick={() => onChange(o.v)}
          className={`rounded-md px-3.5 py-1.5 text-[13px] font-medium transition-colors ${
            value === o.v
              ? "bg-surface-hover text-cream"
              : "text-muted hover:bg-surface-2 hover:text-cream"
          }`}
        >
          {o.label}
        </button>
      ))}
    </span>
  );
}

// ProxyPicker shows which reverse proxy fronts the server's domains and offers
// the other one. Switching is confirmed first; it moves every domain across.
function ProxyPicker({ server, onSwitch }: { server: ServerView; onSwitch: (to: "nginx" | "traefik") => void }) {
  const current = server.proxy === "traefik" ? "traefik" : "nginx";
  const options: { id: "nginx" | "traefik"; label: string; hint: string }[] = [
    { id: "nginx", label: "nginx", hint: "default · certbot" },
    { id: "traefik", label: "Traefik", hint: "optional · container, auto TLS" },
  ];
  return (
    <div className="flex flex-col gap-2 border-t border-line px-4 py-3 sm:flex-row sm:items-center sm:justify-between">
      <div>
        <p className="text-[13px] font-medium text-cream">Reverse proxy</p>
        <p className="text-[12px] text-muted">What serves this server&apos;s domains over HTTPS.</p>
      </div>
      <div className="inline-flex rounded-md border border-line bg-surface p-0.5">
        {options.map((o) => (
          <button
            key={o.id}
            type="button"
            onClick={() => o.id !== current && onSwitch(o.id)}
            aria-pressed={o.id === current}
            title={o.hint}
            className={`rounded px-3 py-1 text-[12px] font-medium transition-colors ${
              o.id === current ? "bg-surface-hover text-cream" : "text-muted hover:text-cream"
            }`}
          >
            {o.label}
          </button>
        ))}
      </div>
    </div>
  );
}
