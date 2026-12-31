"use client";

import { useCallback, useEffect, useRef, useState, useTransition } from "react";
import { useRouter, useSearchParams } from "next/navigation";
import { Badge, type Tone } from "@/components/badge";
import { deployState, type DeployState } from "@/lib/status";
import { ServerAvatar } from "@/components/server-avatar";
import { StreamLog } from "@/components/stream-log";
import { ConfirmAction } from "@/components/confirm-action";
import { ServerDomains, type DomainFormValue } from "@/components/server-domains";
import {
  ArrowRight,
  ChevronRight,
  CircleCheck,
  CircleDot,
  CircleX,
  ExternalLink,
  GithubMark,
  Refresh,
  Terminal,
  Trash,
} from "@/components/icons";
import type { Deployment, DeployRun, Release, ReleaseStatus, RunStatus } from "@/lib/data";
import type { Domain, ServerView } from "@/lib/servers";
import { domainBelongsTo } from "@/lib/domain-owner";
import {
  type ServerMetrics,
  fetchServerMetrics,
  fmtDisk,
  fmtLoad,
  fmtMem,
  fmtUptime,
} from "@/lib/server-metrics";
import {
  type GithubConclusion,
  type GithubStatus,
  type RunJob,
  type RunSteps,
  fetchRunSteps,
  runActive,
} from "@/lib/run-steps";
import { splitLogTimestamp, formatLogTimestamp, fetchDeploymentLogs, fetchServerLogs, type ContainerLog } from "@/lib/server-logs";
import { classifyJobLogLine, fetchJobLogs } from "@/lib/job-logs";
import { type DomainPreview, deploymentPath, dnsConflicts, domainAddSummary, fetchDomainPreview, formatDomainPreview, previewKey } from "@/lib/domain-preview";
import { DnsPlan } from "@/components/domain-dns";
import { type DashboardTool, installedDashboards } from "@/lib/dashboards";
import { UsagePanel } from "@/components/usage-panel";
import { type AppHealth, clearDeployLock, deleteDeployment, fetchAppHealth } from "@/lib/app-health";
import { getRepoBranches } from "@/lib/branches";
import {
  type ApplyResult,
  type DeploymentSecret,
  type DeploymentSecrets,
  deleteDeploymentSecret,
  fetchDeploymentSecrets,
  setDeploymentSecrets,
} from "@/lib/secrets";
import { type UptimeKumaAdmin, fetchUptimeKumaAdmin, resetUptimeKumaAdmin } from "@/lib/uptime-kuma-admin";

const runColor: Record<RunStatus, string> = {
  success: "bg-blue",
  failed: "bg-err",
  running: "bg-warn",
};

// Release status extends run status with "pending" (recorded at deploy time, no
// completed run yet). Dot colours and Badge tones reuse the run palette.
const releaseColor: Record<ReleaseStatus, string> = {
  ...runColor,
  pending: "bg-muted",
};

const releaseTone: Record<ReleaseStatus, Tone> = {
  success: "ok",
  failed: "err",
  running: "warn",
  pending: "neutral",
};

const STATE_TONE: Record<DeployState, Tone> = { ready: "ok", failing: "err", deploying: "warn", pending: "neutral", idle: "neutral" };

// deploymentKey identifies a deployment card by (app, environment) — one app can
// have several environments, so app alone is not unique. JSON.stringify gives a
// collision-free, text-safe key used for the open/health/deleted state.
function deploymentKey(d: Deployment | undefined): string {
  // repo is "owner/repo" — with environment it is the deployment's unique
  // identity (app names can collide across repos, so don't key on app).
  return d ? JSON.stringify([d.repo, d.environment]) : "";
}

// Environments sort production first, then staging, then the rest alphabetically,
// so a repo card lists its targets in operational priority.
const ENV_ORDER: Record<string, number> = { production: 0, staging: 1 };
function envRank(env: string): number {
  return env in ENV_ORDER ? ENV_ORDER[env] : 2;
}

// RepoGroup collects one repository's environments (each a Deployment) under a
// single card — the environment is the first-class unit, and a repo owns several.
type RepoGroup = { repo: string; owner: string; app: string; environments: Deployment[] };

// groupByRepo turns the flat per-environment list into one group per repository.
// The app label is deterministic: the production environment's app name, else the
// first environment's, so environments disagreeing never flickers the title.
function groupByRepo(deployments: Deployment[]): RepoGroup[] {
  const groups = new Map<string, Deployment[]>();
  for (const d of deployments) {
    const list = groups.get(d.repo);
    if (list) list.push(d);
    else groups.set(d.repo, [d]);
  }
  return Array.from(groups.entries()).map(([repo, envs]) => {
    const environments = [...envs].sort(
      (a, b) =>
        envRank(a.environment) - envRank(b.environment) || a.environment.localeCompare(b.environment),
    );
    const [owner] = splitRepo(repo);
    const headline = environments.find((e) => e.environment === "production") ?? environments[0];
    return { repo, owner, app: headline?.app ?? repo, environments };
  });
}

// defaultEnv picks the environment a repo card opens to: production if present,
// else the first by ordering.
function defaultEnv(group: RepoGroup): string {
  const prod = group.environments.find((e) => e.environment === "production");
  return (prod ?? group.environments[0])?.environment ?? "";
}

// How often to re-poll the GitHub run walkthrough while a run is in progress.
const STEP_POLL_MS = 4000;

export function MonitorView({
  deployments,
  servers,
  stamp,
  isAdmin = false,
}: {
  deployments: Deployment[];
  servers: ServerView[];
  stamp: string;
  // Admins also see each server's monitoring tools (their logins are admin-only).
  isAdmin?: boolean;
}) {
  const router = useRouter();
  // After a successful deploy the configure page sends the operator here with
  // ?owner=<o>&repo=<r>&environment=<env>, so open that deployment; otherwise
  // open the first one. Deployments are identified by (owner/repo, environment) —
  // an app name can collide across repos, so match on the repo, not the app.
  const params = useSearchParams();
  const ownerParam = params.get("owner");
  const repoParam = params.get("repo");
  const envParam = params.get("environment");
  // A card is one repository; `open` is the open repo ("owner/repo"), and
  // selectedEnvByRepo tracks which environment chip is active within each card.
  const [open, setOpen] = useState<string>(() => {
    const fullRepo = ownerParam && repoParam ? `${ownerParam}/${repoParam}` : "";
    const match = deployments.find((d) => d.repo === fullRepo);
    return (match ?? deployments[0])?.repo ?? "";
  });
  const [selectedEnvByRepo, setSelectedEnvByRepo] = useState<Record<string, string>>(() =>
    ownerParam && repoParam && envParam ? { [`${ownerParam}/${repoParam}`]: envParam } : {},
  );
  const [refreshing, startRefresh] = useTransition();
  const [metrics, setMetrics] = useState<Record<string, ServerMetrics | null>>({});
  const [serverList, setServerList] = useState<ServerView[]>(servers);
  const serverById = new Map(serverList.map((s) => [s.id, s]));

  // App health per deployment, keyed by (app, environment): undefined = not
  // probed yet, null = could not reach the backend (unknown), otherwise the
  // probe result.
  const [health, setHealth] = useState<Record<string, AppHealth | null>>({});
  // The delete confirmation gate (the open deployment to forget), and the set of
  // deployment keys already dropped locally so their cards disappear immediately
  // on delete.
  const [confirmDelete, setConfirmDelete] = useState<Deployment | null>(null);
  const [confirmClearLock, setConfirmClearLock] = useState<Deployment | null>(null);
  const [deletedKeys, setDeletedKeys] = useState<Set<string>>(new Set());
  const visibleDeployments = deployments.filter((d) => !deletedKeys.has(deploymentKey(d)));
  const repoGroups = groupByRepo(visibleDeployments);

  // The open repo group and, within it, the selected environment's deployment.
  // The selection falls back to the default when unset or no longer present (e.g.
  // after the selected environment was deleted).
  const openGroup = repoGroups.find((g) => g.repo === open);
  const selectedEnv =
    openGroup && openGroup.environments.some((e) => e.environment === selectedEnvByRepo[open])
      ? selectedEnvByRepo[open]
      : openGroup
        ? defaultEnv(openGroup)
        : "";
  const openDeployment = openGroup?.environments.find((e) => e.environment === selectedEnv);
  const openKey = deploymentKey(openDeployment);

  // Probe the open deployment's health on demand (no daemon), keyed by (repo,
  // environment) so switching the environment chip re-probes the newly selected
  // one. setState only runs in the resolved callback, never synchronously.
  useEffect(() => {
    if (!openDeployment || openKey in health) return;
    const ctrl = new AbortController();
    const [owner, repo] = splitRepo(openDeployment.repo);
    fetchAppHealth(owner, repo, openDeployment.environment, ctrl.signal).then((h) =>
      setHealth((prev) => ({ ...prev, [openKey]: h })),
    );
    return () => ctrl.abort();
  }, [openKey, health, openDeployment]);

  // confirmDeployDelete forgets a deployment's tracking, drops its card locally,
  // then refreshes to re-pull authoritative state. Runs from an event handler.
  async function confirmDeployDelete(d: Deployment) {
    setConfirmDelete(null);
    const [owner, repo] = splitRepo(d.repo);
    const ok = await deleteDeployment(owner, repo, d.environment);
    if (!ok) return;
    setDeletedKeys((prev) => new Set(prev).add(deploymentKey(d)));
    startRefresh(() => router.refresh());
  }

  // confirmLockClear force-releases a stuck deploy lock, then refreshes to
  // re-pull authoritative lock state. Runs from an event handler.
  async function confirmLockClear(d: Deployment) {
    setConfirmClearLock(null);
    const [owner, repo] = splitRepo(d.repo);
    const ok = await clearDeployLock(owner, repo, d.environment);
    if (!ok) return;
    startRefresh(() => router.refresh());
  }

  // Live streams (add domain / remove domain) for the open card. Each only
  // opens after its ConfirmAction gate is confirmed.
  // A change from the Domains tab captures the deployment it was launched from
  // and goes through that deployment's own routes (anyone with push access; the
  // backend checks the port and host are the deployment's, and records the
  // port). Capturing it means switching the environment chip mid-stream can't
  // retarget it. Without a deployment (an admin putting a domain on a
  // dashboard), the admin server routes are used.
  const [domainTarget, setDomainTarget] = useState<
    | { server: ServerView; mode: "add"; value: DomainFormValue; deployment?: Deployment }
    | { server: ServerView; mode: "remove"; host: string; deployment?: Deployment }
    | null
  >(null);

  // Confirmation gates. Nothing touches a server until one is confirmed.
  const [confirmDomain, setConfirmDomain] = useState<
    | { server: ServerView; mode: "add"; value: DomainFormValue; deployment?: Deployment }
    | { server: ServerView; mode: "remove"; host: string; deployment?: Deployment }
    | null
  >(null);
  // The add-domain preview (nginx config + script), keyed by the host it was
  // fetched for. Keying by host means a stale preview from a previous host is
  // never shown and the effect never resets state synchronously; data null means
  // the fetch was attempted but returned nothing.
  const [previewState, setPreviewState] = useState<{ host: string; data: DomainPreview | null } | null>(null);

  const repoCount = new Set(visibleDeployments.map((d) => d.repo)).size;
  const liveCount = visibleDeployments.filter((d) => d.status === "live").length;
  const failingCount = visibleDeployments.filter((d) => d.status === "failing").length;
  const openServerId = openDeployment?.serverId ?? "";

  // Read the open deployment's server metrics on demand (no daemon), keyed by
  // server id. Poll while the card is open so a transient SSH miss or a cold
  // backend recovers on its own, and only ever store a real reading: a later
  // miss never clobbers the last good one, so the cards stay populated and
  // never fall back to n/a once they have loaded.
  useEffect(() => {
    if (!openServerId) return;
    const ctrl = new AbortController();
    let active = true;
    const read = () => {
      fetchServerMetrics(openServerId, ctrl.signal).then((m) => {
        if (active && m) setMetrics((prev) => ({ ...prev, [openServerId]: m }));
      });
    };
    read();
    const timer = setInterval(read, 8000);
    return () => {
      active = false;
      clearInterval(timer);
      ctrl.abort();
    };
  }, [openServerId]);

  // When the add-domain gate opens, fetch the exact nginx config + script the
  // backend would write, so the operator sees precisely what runs before it
  // does. State is only set in the resolved callback (never synchronously in the
  // effect body); staleness is handled by keying the result to the host.
  useEffect(() => {
    if (!confirmDomain || confirmDomain.mode !== "add") return;
    const host = previewKey(confirmDomain.value);
    const ctrl = new AbortController();
    const dep = confirmDomain.deployment;
    fetchDomainPreview(confirmDomain.value, confirmDomain.server.id, ctrl.signal, dep && deploymentRef(dep))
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

  function refresh() {
    setMetrics({}); // drop cached metrics so the open server re-reads
    setHealth({}); // drop cached health so the open app is re-probed
    startRefresh(() => router.refresh()); // re-pull deployments + their runs
  }

  // After a successful domain change, reflect it locally so the panels stay
  // current without a refetch, then refresh to re-pull authoritative state.
  function recordDomainAdd(serverId: string, value: DomainFormValue, deployment?: Deployment) {
    const entry: Domain = {
      host: value.host,
      aliases: value.aliases,
      upstream: value.upstream,
      email: value.email || undefined,
      createdAt: new Date().toISOString(),
      deployment: deployment?.deploymentId || undefined,
    };
    setServerList((list) =>
      list.map((s) =>
        s.id === serverId
          ? { ...s, domains: [...(s.domains ?? []).filter((d) => d.host !== entry.host), entry] }
          : s,
      ),
    );
  }
  function recordDomainRemove(serverId: string, host: string) {
    setServerList((list) =>
      list.map((s) =>
        s.id === serverId ? { ...s, domains: (s.domains ?? []).filter((d) => d.host !== host) } : s,
      ),
    );
  }

  return (
    <main className="mx-auto flex w-full max-w-[1200px] flex-1 flex-col px-4 pb-16 pt-6 sm:px-6 lg:px-8 lg:pt-8">
      {/* Dashboard-first header: state and actions in the first viewport, no hero.
          The summary line is operational — repositories and environments are
          distinct counts, and idle is neither live nor failing. */}
      <div className="flex items-end justify-between gap-4 border-b border-line pb-5">
        <div>
          <h1 className="text-[22px] font-semibold tracking-tight text-cream">Deployments</h1>
          <p className="mt-1 text-[13px] text-muted">
            <span className="font-semibold text-cream">{repoCount}</span>{" "}
            {repoCount === 1 ? "repository" : "repositories"}
            {" · "}
            <span className="font-semibold text-cream">{visibleDeployments.length}</span>{" "}
            {visibleDeployments.length === 1 ? "environment" : "environments"}
            {" · "}
            <span className="font-semibold text-ok">{liveCount}</span>{" "}live
            {" · "}
            <span className={`font-semibold ${failingCount > 0 ? "text-err" : "text-muted"}`}>
              {failingCount}
            </span>{" "}
            failing
            <span className="text-faint"> · {stamp}</span>
          </p>
        </div>
        <button
          onClick={refresh}
          disabled={refreshing}
          className="flex shrink-0 items-center gap-2 rounded-md border border-line bg-surface px-3 py-2 text-[13px] font-medium text-cream transition-colors hover:bg-surface-hover disabled:opacity-60"
        >
          <Refresh className={refreshing ? "animate-spin" : ""} /> {refreshing ? "Refreshing…" : "Refresh"}
        </button>
      </div>

      <div className="rise mt-6 flex flex-col gap-5" style={{ animationDelay: "80ms" }}>
        {repoGroups.length === 0 && (
          <p className="rounded-lg border border-dashed border-line px-6 py-16 text-center text-[14px] text-muted">
            Nothing deployed yet. Start a new deployment and its status shows up here.
          </p>
        )}
        {repoGroups.map((group) => {
          const isOpen = open === group.repo;
          // Headline environment (production, else first).
          const headline =
            group.environments.find((e) => e.environment === "production") ?? group.environments[0];
          const anyLocked = group.environments.some((e) => e.locked);
          // Collapsed activity is repo-wide, not just production's: the deploy
          // count sums every environment, and the run strip / "last deploy" track
          // the most operationally-notable environment — a failing one first, then
          // one mid-deploy, else the headline — so a broken or fresher staging is
          // never hidden behind a healthy production. (No absolute timestamps reach
          // the client, so "notable" stands in for a true most-recent sort.)
          const totalDeploys = group.environments.reduce((n, e) => n + (e.deploys ?? 0), 0);
          const activityEnv =
            group.environments.find((e) => e.status === "failing") ??
            group.environments.find((e) => e.locked) ??
            headline;
          return (
            <section key={group.repo} className="relative overflow-hidden rounded-lg border border-line bg-surface">
              <button
                onClick={() => setOpen(isOpen ? "" : group.repo)}
                className="flex w-full items-center gap-4 px-5 py-4 pr-14 text-left transition-colors hover:bg-surface-2"
                aria-expanded={isOpen}
              >
                <ChevronRight className={`text-muted transition-transform ${isOpen ? "rotate-90" : ""}`} />
                <ServerAvatar seed={group.app} />
                <div className="min-w-0 flex-1">
                  <span className="flex flex-wrap items-center gap-2.5">
                    <span className="text-[15px] font-semibold text-cream">{group.app}</span>
                    {/* Per-environment status pills — the source of truth for which
                        environments exist and which is failing (red dot). */}
                    {group.environments.map((e) => (
                      <Badge key={e.environment} tone={STATE_TONE[deployState(e)]} dot>
                        {e.environment}
                      </Badge>
                    ))}
                    {anyLocked && <LockPill />}
                  </span>
                  <span className="mt-1.5 block truncate text-[13px] text-muted">
                    {group.repo} · {group.environments.length}{" "}
                    {group.environments.length === 1 ? "environment" : "environments"}
                  </span>
                </div>
                {activityEnv && <RunStrip runs={activityEnv.runs} />}
                {activityEnv && (
                  <div className="hidden text-right sm:block">
                    <span className="block text-[15px] font-semibold tabular-nums text-cream">{totalDeploys}</span>
                    <span className="block text-[11px] text-muted">deploys · last {activityEnv.lastDeploy}</span>
                  </div>
                )}
              </button>

              {isOpen && openDeployment && (
                <>
                  <EnvironmentSwitcher
                    group={group}
                    selectedEnv={openDeployment.environment}
                    onSelect={(env) =>
                      setSelectedEnvByRepo((prev) => ({ ...prev, [group.repo]: env }))
                    }
                  />
                  {/* Keyed by (repo, environment) so switching the environment chip
                      remounts the card — resetting its env-scoped state (loaded
                      secrets, active tab, logs) instead of showing the previous
                      environment's data against the new one. */}
                  <ExpandedCard
                    key={openKey}
                    deployment={openDeployment}
                    server={serverById.get(openDeployment.serverId)}
                    metrics={metrics[openDeployment.serverId]}
                    health={health[openKey]}
                    siblings={group.environments.filter(
                      (e) => e.environment !== openDeployment.environment,
                    )}
                    isAdmin={isAdmin}
                    onAddDomain={(server, value) =>
                      setConfirmDomain({ server, mode: "add", value, deployment: openDeployment })
                    }
                    onRemoveDomain={(server, host) =>
                      setConfirmDomain({ server, mode: "remove", host, deployment: openDeployment })
                    }
                    onAddDashboardDomain={(server, value) => setConfirmDomain({ server, mode: "add", value })}
                    onDelete={() => setConfirmDelete(openDeployment)}
                    onClearLock={() => setConfirmClearLock(openDeployment)}
                  />
                </>
              )}
            </section>
          );
        })}
      </div>

      {/* Live streams: each opens only after its gate is confirmed. */}
      {domainTarget && (
        <StreamLog
          title={
            domainTarget.mode === "add"
              ? `adding ${domainTarget.value.host}`
              : `removing ${domainTarget.host}`
          }
          subtitle={domainTarget.server.ip}
          timezone={domainTarget.server.timezone}
          url={domainStreamUrl(domainTarget)}
          body={domainStreamBody(domainTarget)}
          onDone={(ok) => {
            if (!ok) return;
            if (domainTarget.mode === "add") recordDomainAdd(domainTarget.server.id, domainTarget.value, domainTarget.deployment);
            else recordDomainRemove(domainTarget.server.id, domainTarget.host);
            startRefresh(() => router.refresh());
          }}
          onClose={() => setDomainTarget(null)}
        />
      )}

      {/* Confirmation gates. */}
      {confirmDomain && confirmDomain.mode === "add" && (
        <ConfirmAction
          title={`add ${confirmDomain.value.host}`}
          subtitle={confirmDomain.server.ip}
          summary={
            <>
              berth will configure <span className="text-cream">{confirmDomain.server.name}</span>{" "}to
              front <span className="text-cream">{confirmDomain.value.host}</span>{" "}on https, proxying to
              your app on port <span className="text-cream">{confirmDomain.value.upstream}</span>.{" "}
              {`${domainAddSummary(confirmDomain.server.proxy, confirmDomain.value.host)} nothing runs until you confirm.`}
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

      {/* Delete a deployment: type-to-confirm, honest about what it does and
          does not do. It only removes berth's local tracking. */}
      {confirmDelete && (
        <ConfirmAction
          title={`delete ${confirmDelete.app}`}
          subtitle="tear this deployment down"
          destructive
          requireTyping={confirmDelete.app}
          summary={
            <>
              this tears down <span className="text-cream">{confirmDelete.app}</span>. berth stops and
              removes its running container on{" "}
              <span className="text-cream">{serverById.get(confirmDelete.serverId)?.name ?? confirmDelete.serverId}</span>,
              deletes the deploy workflow from{" "}
              <span className="text-cream">{confirmDelete.repo}</span>{" "}so a future push no longer deploys it,
              and forgets the deployment record and its history. this cannot be undone. type the app name to
              confirm.
            </>
          }
          stepsLabel="what deleting does"
          steps={[
            `stop and remove the running container for ${confirmDelete.app} on ${serverById.get(confirmDelete.serverId)?.name ?? confirmDelete.serverId}`,
            `delete the deploy workflow and deploy.sh from ${confirmDelete.repo} so it no longer deploys`,
            "remove the deployment record and its append-only history from berth",
          ]}
          confirmLabel="delete deployment"
          onConfirm={() => void confirmDeployDelete(confirmDelete)}
          onCancel={() => setConfirmDelete(null)}
        />
      )}

      {/* Clear a stuck deploy lock: a recovery escape hatch, not destructive. */}
      {confirmClearLock && (
        <ConfirmAction
          title={`clear lock on ${confirmClearLock.app}`}
          subtitle="allow a new deploy to start"
          summary={
            <>
              this force-releases the deploy lock on <span className="text-cream">{confirmClearLock.app}</span>{" "}
              so a new deploy can start. only do this if a previous deploy wedged and left the target
              locked — clearing it while a deploy is genuinely running could let two deploys race.
            </>
          }
          stepsLabel="what clearing does"
          steps={[
            `release berth's in-process deploy lock for ${confirmClearLock.app}`,
            "does not touch the server, the running app, or GitHub — it only frees the local lock",
          ]}
          confirmLabel="clear stuck lock"
          onConfirm={() => void confirmLockClear(confirmClearLock)}
          onCancel={() => setConfirmClearLock(null)}
        />
      )}
    </main>
  );
}

// LockPill shows on a card while a deploy to this target is in flight (the
// backend's per-target deploy lock is held), with how long it has been held.
function LockPill({ since }: { since?: string }) {
  return (
    <Badge tone="warn" dot>
      deploying{since ? ` · ${since}` : ""}
    </Badge>
  );
}

// HealthBanner is the prominent app-health read inside the open card: a clear
// healthy/unhealthy state, what was probed, and an honest "unknown" when the
// probe could not reach the backend. It is the SSH up/down indicator; the
// embedded Uptime Kuma dashboard is the detailed view.
function HealthBanner({ health }: { health: AppHealth | null | undefined }) {
  if (health === undefined) {
    return (
      <div className="mt-6 flex items-center gap-3 rounded-lg border border-line bg-surface-2/50 px-4 py-3">
        <CircleDot className="animate-pulse text-muted" />
        <span className="text-[13px] text-muted">Checking whether the app responds…</span>
      </div>
    );
  }
  if (health === null) {
    return (
      <div className="mt-6 flex items-center gap-3 rounded-lg border border-line bg-surface-2/50 px-4 py-3">
        <CircleDot className="text-muted" />
        <span className="text-[13px] text-muted">
          Health unknown: Berth couldn&apos;t probe the app. The server may not be set up, or is unreachable.
        </span>
      </div>
    );
  }
  if (health.reachable) {
    return (
      <div className="mt-6 flex items-center gap-3 rounded-lg border border-ok/30 bg-ok/[0.06] px-4 py-3">
        <CircleCheck className="text-ok" />
        <span className="text-[13px] text-cream">
          Healthy{health.status ? ` (http ${health.status})` : ""}
          {health.target && <span className="text-muted"> · {health.target}</span>}
        </span>
      </div>
    );
  }
  return (
    <div className="mt-6 flex items-center gap-3 rounded-lg border border-err/30 bg-err/[0.06] px-4 py-3">
      <CircleX className="text-err" />
      <span className="text-[13px] text-cream">
        Not responding{health.status ? ` (http ${health.status})` : ""}
        {health.detail && <span className="text-muted"> · {health.detail}</span>}
      </span>
    </div>
  );
}

// EnvironmentSwitcher is the row of environment chips at the top of an open repo
// card: it selects which environment the tabs below reflect, and "+ environment"
// opens a lightweight name -> branch form that routes to the configure page
// (environment-first; branch is one attribute of the environment, set there).
function EnvironmentSwitcher({
  group,
  selectedEnv,
  onSelect,
}: {
  group: RepoGroup;
  selectedEnv: string;
  onSelect: (env: string) => void;
}) {
  const router = useRouter();
  const [owner, repo] = splitRepo(group.repo);
  const [showAdd, setShowAdd] = useState(false);
  const [newEnv, setNewEnv] = useState("");
  const [newBranch, setNewBranch] = useState("");
  const [branches, setBranches] = useState<string[] | null>(null);

  // The new environment defaults to the repo's production (else first) server;
  // the operator can change it on the configure page.
  const defaultServer =
    (group.environments.find((e) => e.environment === "production") ?? group.environments[0])
      ?.serverId ?? "";

  // Load the repo's branches once the add form is opened (never synchronously).
  useEffect(() => {
    if (!showAdd || branches !== null) return;
    const ctrl = new AbortController();
    getRepoBranches(owner, repo, ctrl.signal).then((list) => {
      if (!ctrl.signal.aborted) setBranches(list);
    });
    return () => ctrl.abort();
  }, [showAdd, branches, owner, repo]);

  const envInvalid = newEnv.trim() !== "" && !/^[A-Za-z0-9._-]+$/.test(newEnv.trim());

  return (
    <div className="flex flex-col gap-3 border-t border-line bg-surface-2/50 px-5 py-3 sm:px-6">
      <div className="flex flex-wrap items-center gap-2">
        <span className="mr-1 text-[12px] font-medium text-muted">Environment</span>
        {group.environments.map((e) => {
          const active = e.environment === selectedEnv;
          return (
            <button
              key={e.environment}
              onClick={() => onSelect(e.environment)}
              aria-pressed={active}
              className={`inline-flex items-center gap-2 rounded-md border px-3 py-1.5 text-[13px] font-medium transition-colors ${
                active
                  ? "border-line-strong bg-surface-hover text-cream"
                  : "border-line text-muted hover:bg-surface-2 hover:text-cream"
              }`}
            >
              <span
                className={`h-1.5 w-1.5 rounded-full ${
                  { ready: "bg-ok", failing: "bg-err", deploying: "bg-warn", pending: "bg-faint", idle: "bg-faint" }[deployState(e)]
                }`}
              />
              {e.environment}
            </button>
          );
        })}
        <button
          onClick={() => setShowAdd((v) => !v)}
          aria-expanded={showAdd}
          className="inline-flex items-center gap-1 rounded-md border border-dashed border-line px-3 py-1.5 text-[13px] font-medium text-muted transition-colors hover:border-line-strong hover:text-cream"
        >
          + environment
        </button>
      </div>

      {showAdd && (
        <form
          onSubmit={(e) => {
            e.preventDefault();
            const env = newEnv.trim();
            const branch = newBranch.trim();
            if (!env || !branch || envInvalid) return;
            router.push(
              `/configure?repo=${encodeURIComponent(group.repo)}&environment=${encodeURIComponent(env)}&branch=${encodeURIComponent(branch)}&server=${encodeURIComponent(defaultServer)}`,
            );
          }}
          className="rounded-lg border border-dashed border-line bg-surface/60 p-4"
        >
          <p className="text-[13px] leading-6 text-body">
            name the environment and pick its branch. the configure page opens prefilled, where you set its
            variables and domain, then deploy.
          </p>
          <div className="mt-3 flex flex-col gap-2 sm:flex-row">
            <input
              value={newEnv}
              onChange={(e) => setNewEnv(e.target.value)}
              placeholder="environment, e.g. staging"
              spellCheck={false}
              autoCapitalize="off"
              autoCorrect="off"
              className="min-w-0 flex-1 rounded-md border border-line bg-bg px-3 py-2 font-mono text-[13px] text-cream placeholder:text-faint focus:border-line-strong focus:outline-none"
            />
            {branches && branches.length > 0 ? (
              <select
                value={newBranch}
                onChange={(e) => setNewBranch(e.target.value)}
                className="min-w-0 flex-1 rounded-md border border-line bg-bg px-3 py-2 font-mono text-[13px] text-cream focus:border-line-strong focus:outline-none"
              >
                <option value="" className="text-faint">
                  pick a branch from github
                </option>
                {branches.map((b) => (
                  <option key={b} value={b}>
                    {b}
                  </option>
                ))}
              </select>
            ) : (
              <input
                value={newBranch}
                onChange={(e) => setNewBranch(e.target.value)}
                placeholder={branches === null ? "reading branches from github," : "branch, e.g. main"}
                spellCheck={false}
                autoCapitalize="off"
                autoCorrect="off"
                className="min-w-0 flex-1 rounded-md border border-line bg-bg px-3 py-2 font-mono text-[13px] text-cream placeholder:text-faint focus:border-line-strong focus:outline-none"
              />
            )}
            <button
              type="submit"
              disabled={newEnv.trim() === "" || newBranch.trim() === "" || envInvalid}
              className="shrink-0 rounded-md border border-line-strong bg-surface-hover px-4 py-2 text-[13px] font-medium text-cream transition-colors hover:bg-surface-hover disabled:cursor-not-allowed disabled:opacity-40"
            >
              configure
            </button>
          </div>
          {envInvalid && (
            <p className="mt-2 text-[12px] text-err">
              environment names use letters, numbers, dots, dashes, and underscores.
            </p>
          )}
        </form>
      )}
    </div>
  );
}

// InfoTile is one read-only key/value cell in the overview/settings grids.
function InfoTile({ label, value, href }: { label: string; value: string; href?: string }) {
  return (
    <div className="bg-surface px-5 py-4">
      <p className="text-[12px] text-muted first-letter:uppercase">{label}</p>
      {href ? (
        <a
          href={href}
          target="_blank"
          rel="noopener noreferrer"
          className="mt-1.5 block truncate text-[14px] font-medium text-cream hover:underline"
        >
          {value}
        </a>
      ) : (
        <p className="mt-1.5 truncate text-[14px] font-medium text-cream" title={value}>
          {value}
        </p>
      )}
    </div>
  );
}

// ExpandedCard is the open environment's full body: a tabbed surface with an
// overview (state, health, metrics, links), the deploys history (walkthrough +
// runs + releases), container logs, secrets, custom domains, monitoring, and
// settings (metadata + the danger zone). Everything is scoped to the selected
// environment's deployment.
function ExpandedCard({
  deployment: d,
  server,
  metrics: m,
  health,
  siblings,
  isAdmin,
  onAddDomain,
  onRemoveDomain,
  onAddDashboardDomain,
  onDelete,
  onClearLock,
}: {
  deployment: Deployment;
  server?: ServerView;
  metrics: ServerMetrics | null | undefined;
  health: AppHealth | null | undefined;
  // The repo's other environments, for the secrets-compare row.
  siblings: Deployment[];
  isAdmin: boolean;
  onAddDomain: (server: ServerView, value: DomainFormValue) => void;
  onRemoveDomain: (server: ServerView, host: string) => void;
  // A dashboard's domain points at the tool's port, not the app's, so it goes
  // through the admin server route rather than the deployment's.
  onAddDashboardDomain: (server: ServerView, value: DomainFormValue) => void;
  onDelete: () => void;
  onClearLock: () => void;
}) {
  const latest = d.runs[0];
  const [owner, repo] = splitRepo(d.repo);
  const live = d.liveUrl ? d.liveUrl.replace(/^https?:\/\//, "") : "";
  const dashboards = isAdmin ? installedDashboards(server?.options) : [];

  // Custom domains are scoped to this environment: the ones tagged with it, or
  // untagged ones on its port (the same rule the backend uses), so one server
  // hosting several environments never cross-lists another's domain.
  const envPort = d.port > 0 ? String(d.port) : undefined;
  const envDomains = (server?.domains ?? []).filter((dm) => domainBelongsTo(dm, d));

  type TabKey = "overview" | "deploys" | "logs" | "usage" | "secrets" | "domains" | "monitoring" | "settings";

  // Per-environment secret names, fetched lazily when the secrets tab opens.
  // GitHub Actions secret values are write-only, so only names + updated times
  // come back. Kept here so the tab label can show the count and a mutation in
  // the panel can refetch via reloadSecrets.
  const [secrets, setSecrets] = useState<DeploymentSecrets | null>(null);
  const reloadSecrets = useCallback(() => {
    fetchDeploymentSecrets(owner, repo, d.environment).then(setSecrets);
  }, [owner, repo, d.environment]);

  const timelineCount = d.timeline?.length ?? 0;
  const tabs: { key: TabKey; label: string }[] = [
    { key: "overview", label: "Overview" },
    { key: "deploys", label: `Deploys${d.deploys ? ` (${d.deploys})` : ""}` },
    { key: "logs", label: "Logs" },
    ...(server && d.environment ? [{ key: "usage" as const, label: "Usage" }] : []),
    ...(server && d.environment
      ? [{ key: "secrets" as const, label: `Secrets${secrets ? ` (${secrets.secrets.length})` : ""}` }]
      : []),
    ...(server ? [{ key: "domains" as const, label: `Domains (${envDomains.length})` }] : []),
    ...(server && dashboards.length > 0
      ? [{ key: "monitoring" as const, label: `Monitoring (${dashboards.length})` }]
      : []),
    { key: "settings", label: "Settings" },
  ];

  // Default to "overview" — the environment's current-state home (URL, branch,
  // server, health, last deploy, metrics, domains). Diagnostics and dangerous
  // actions live one click away in the other tabs.
  const [tab, setTab] = useState<TabKey>("overview");

  // Pull the environment's secret names lazily, once the secrets tab is opened.
  // setState only fires from the resolved callback, never synchronously.
  useEffect(() => {
    if (tab !== "secrets" || secrets !== null) return;
    const ctrl = new AbortController();
    fetchDeploymentSecrets(owner, repo, d.environment, ctrl.signal).then((data) => {
      if (!ctrl.signal.aborted && data) setSecrets(data);
    });
    return () => ctrl.abort();
  }, [tab, secrets, owner, repo, d.environment]);

  return (
    <div className="border-t border-line px-5 pb-6 sm:px-6">
      <div className="space-y-5">
        {/* tab bar: only the active panel renders below, keeping the card short. */}
        <div className="-mx-5 overflow-x-auto border-b border-line px-5 sm:-mx-6 sm:px-6">
          <span role="tablist" aria-label="deployment sections" className="flex items-center gap-5">
            {tabs.map((t) => {
              const active = tab === t.key;
              return (
                <button
                  key={t.key}
                  role="tab"
                  aria-selected={active}
                  onClick={() => setTab(t.key)}
                  className={`-mb-px shrink-0 border-b-2 py-3 text-[13px] font-medium transition-colors ${
                    active ? "border-cream text-cream" : "border-transparent text-muted hover:text-cream"
                  }`}
                >
                  {t.label}
                </button>
              );
            })}
          </span>
        </div>

        {/* overview: the environment's current state — status, health, metrics,
            links, and identity. Kept compact; deeper detail lives in other tabs. */}
        {tab === "overview" && (
          <div className="space-y-5">
            <div className="flex flex-col gap-5 sm:flex-row sm:items-center sm:justify-between">
              <div className="flex items-center gap-4">
                <DeployStatusBadge status={latest?.status} />
                <div>
                  <p className="text-[15px] font-semibold text-cream">
                    {latest
                      ? latest.status === "success"
                        ? "Latest deployment succeeded"
                        : latest.status === "failed"
                          ? "Latest deployment failed"
                          : "Deployment is running"
                      : "No deployment runs yet"}
                  </p>
                  <p className="mt-0.5 text-[13px] text-muted">
                    {latest ? `${latest.message} · ${latest.when}` : "Runs show up here after the next push or deploy"}
                  </p>
                </div>
              </div>
              <div className="flex flex-wrap items-center gap-2.5">
                {d.liveUrl && (
                  <a
                    href={d.liveUrl}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="flex items-center gap-2 rounded-md bg-cream px-3 py-2 text-[13px] font-medium text-bg transition-opacity hover:opacity-90"
                  >
                    Visit <span className="data">{live}</span> <ArrowRight />
                  </a>
                )}
                {d.workflowUrl && (
                  <a
                    href={d.workflowUrl}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="flex items-center gap-2 rounded-md border border-line px-3 py-2 text-[13px] font-medium text-body transition-colors hover:border-line-strong hover:text-cream"
                  >
                    <GithubMark /> Workflow <ExternalLink />
                  </a>
                )}
              </div>
            </div>

            <HealthBanner health={health} />

            <div className="grid grid-cols-2 gap-px overflow-hidden rounded-lg border border-line bg-line sm:grid-cols-4">
              <BigMetric label="CPU load" value={m ? fmtLoad(m) : "reading…"} />
              <BigMetric label="memory" value={m ? fmtMem(m) : "reading…"} />
              <BigMetric label="disk" value={m ? fmtDisk(m) : "reading…"} />
              <BigMetric label="uptime" value={m ? fmtUptime(m) : "reading…"} />
            </div>

            <dl className="grid grid-cols-2 gap-px overflow-hidden rounded-lg border border-line bg-line sm:grid-cols-4">
              <InfoTile label="branch" value={d.branch} />
              <InfoTile label="server" value={server?.name ?? d.serverId} />
              <InfoTile label="last deploy" value={d.lastDeploy} />
              <InfoTile
                label="custom domains"
                value={envDomains.length ? envDomains.map((dm) => dm.host).join(", ") : "none"}
              />
            </dl>
          </div>
        )}

        {/* deploys: the live walkthrough, recent runs, and release history. */}
        {tab === "deploys" && (
          <div className="space-y-6">
            <RunWalkthrough
              owner={owner}
              repo={repo}
              branch={d.branch}
              environment={d.environment}
              latestStatus={latest?.status}
            />
            <div>
              <p className="mb-2 text-[12px] font-medium text-muted">recent runs</p>
              {d.runs.length === 0 ? (
                <p className="text-[14px] text-muted">no runs recorded yet.</p>
              ) : (
                <ul className="divide-y divide-line overflow-hidden rounded-lg border border-line">
                  {d.runs.map((r, i) => (
                    <RunRow key={`${r.runUrl || r.sha}:${i}`} run={r} />
                  ))}
                </ul>
              )}
            </div>
            {timelineCount > 0 && (
              <div>
                <p className="mb-2 text-[12px] font-medium text-muted">
                  releases ({d.deploys ?? 0})
                </p>
                <ul className="divide-y divide-line overflow-hidden rounded-lg border border-line">
                  {(d.timeline ?? []).map((rel, i) => (
                    <ReleaseRow key={i} release={rel} />
                  ))}
                </ul>
              </div>
            )}
          </div>
        )}

        {/* container logs: this deployment's own containers; admins can widen
            to everything running on the server. */}
        {tab === "logs" && (
          <LogsViewer
            owner={owner}
            repo={repo}
            environment={d.environment}
            serverId={d.serverId}
            ready={Boolean(server)}
            isAdmin={isAdmin}
          />
        )}

        {/* per-environment GitHub Actions secrets: names + updated times (values
            are write-only), managed classification, .env.example gaps, compare. */}
        {/* CPU and memory per service: live, or over 1 hour to 30 days */}
        {tab === "usage" && server && d.environment && (
          <UsagePanel owner={owner} repo={repo} environment={d.environment} />
        )}

        {tab === "secrets" && server && d.environment && (
          <SecretsPanel
            owner={owner}
            repo={repo}
            environment={d.environment}
            data={secrets}
            reload={reloadSecrets}
            siblings={siblings}
          />
        )}

        {/* custom domains, scoped to this environment by its published port */}
        {tab === "domains" && server && (
          <div className="overflow-hidden rounded-lg border border-line bg-surface">
            <ServerDomains
              key={`dom:${envPort ?? "none"}:${envDomains.map((dm) => dm.host).join(",")}`}
              server={server}
              onAdd={(value) => onAddDomain(server, value)}
              onRemove={(host) => onRemoveDomain(server, host)}
              scoped
              domains={envDomains}
              defaultPort={envPort}
            />
          </div>
        )}

        {/* monitoring dashboards reached through the ssh tunnel */}
        {tab === "monitoring" && server && dashboards.length > 0 && (
          <DashboardsPanel server={server} dashboards={dashboards} active onAddDomain={onAddDashboardDomain} />
        )}

        {/* settings: read-only metadata + the danger zone (lock recovery, delete) */}
        {tab === "settings" && (
          <div className="space-y-5">
            <dl className="grid grid-cols-2 gap-px overflow-hidden rounded-lg border border-line bg-line sm:grid-cols-3">
              <InfoTile label="environment" value={d.environment} />
              <InfoTile label="branch" value={d.branch} />
              <InfoTile label="server" value={server?.name ?? d.serverId} />
              <InfoTile label="published port" value={d.port > 0 ? String(d.port) : "none"} />
              <InfoTile label="live url" value={live || "none"} href={d.liveUrl || undefined} />
              <InfoTile
                label="workflow"
                value={d.workflowUrl ? "Actions workflow" : "none"}
                href={d.workflowUrl || undefined}
              />
            </dl>

            {/* stuck-lock recovery: only while the deploy lock is held. */}
            {d.locked && (
              <div className="rounded-lg border border-line bg-surface/40 p-5">
                <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
                  <div>
                    <p className="text-[15px] font-medium text-cream">a deploy is in progress</p>
                    <p className="mt-1 max-w-xl text-[13px] leading-6 text-muted">
                      {d.app} is locked{d.lockedSince ? ` (since ${d.lockedSince})` : ""}{" "}while a deploy runs.
                      if a deploy wedged and left it stuck, clear the lock to allow a new deploy.
                    </p>
                  </div>
                  <button
                    onClick={onClearLock}
                    className="flex shrink-0 items-center gap-2 rounded-md border border-line px-4 py-2 text-[13px] font-medium text-body transition-colors hover:bg-surface"
                  >
                    clear stuck lock
                  </button>
                </div>
              </div>
            )}

            {/* danger zone: deleting tears the deployment down. */}
            <div className="rounded-lg border border-err/30 bg-err/[0.03] p-5">
              <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
                <div>
                  <p className="text-[15px] font-medium text-cream">delete this deployment</p>
                  <p className="mt-1 max-w-xl text-[13px] leading-6 text-muted">
                    stops and removes the running container, disables the deploy workflow on the repo, and
                    forgets the record. this cannot be undone.
                  </p>
                </div>
                <button
                  onClick={onDelete}
                  className="flex shrink-0 items-center gap-2 rounded-md border border-err/50 px-4 py-2 text-[13px] font-medium text-err transition-colors hover:bg-err/10"
                >
                  <Trash />{" "}delete deployment
                </button>
              </div>
            </div>
          </div>
        )}
      </div>
    </div>
  );
}

// secretUpdatedLabel renders a secret's GitHub updated-at as a short relative
// time ("3d ago"), or "" when there is no timestamp.
function secretUpdatedLabel(iso: string): string {
  if (!iso) return "";
  const then = new Date(iso).getTime();
  if (!Number.isFinite(then)) return "";
  const secs = Math.max(0, Math.floor((Date.now() - then) / 1000));
  if (secs >= 86400) return `${Math.floor(secs / 86400)}d ago`;
  if (secs >= 3600) return `${Math.floor(secs / 3600)}h ago`;
  if (secs >= 60) return `${Math.floor(secs / 60)}m ago`;
  return "just now";
}

const secretInputCls =
  "min-w-0 flex-1 rounded-md border border-line bg-bg px-3 py-2 font-mono text-[13px] text-cream placeholder:text-faint focus:border-line-strong focus:outline-none";

// applyNotice turns a secret-change ApplyResult into the inline notice: a lime
// "redeploy triggered" when it applied, or a blue warning (the backend's reason,
// e.g. a legacy deployment that needs a full redeploy) when it didn't.
function applyNotice(res: ApplyResult, okText: string): { tone: "info" | "warn"; text: string } {
  if (res.redeployed) return { tone: "info", text: `${okText} Redeploy triggered to apply it.` };
  return { tone: "warn", text: res.message || `${okText} Redeploy to apply it.` };
}

// SecretsPanel is the per-environment secrets tab, laid out as a configuration
// table. GitHub Actions env secrets are the single store: berth shows which
// names are configured (with GitHub's updated time), lets you set values
// (write-only) and delete secrets, but can never read a value back — so there is
// no reveal or copy. Operator variables come first; system-managed connection
// secrets sit under a disclosure.
function SecretsPanel({
  owner,
  repo,
  environment,
  data,
  reload,
  siblings,
}: {
  owner: string;
  repo: string;
  environment: string;
  data: DeploymentSecrets | null;
  reload: () => void;
  siblings: Deployment[];
}) {
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState<{ tone: "info" | "warn" | "error"; text: string } | null>(null);
  const [confirmRemove, setConfirmRemove] = useState<string | null>(null);
  // The add/edit dialog: null when closed. `name` seeds the field (fixed on edit,
  // editable on add).
  const [dialog, setDialog] = useState<{ mode: "add" | "edit"; name: string } | null>(null);

  // Sibling environments' configured secret names for the compare row. Keyed on a
  // serialized identity string so it refetches only when the set of siblings
  // actually changes, not on every parent re-render.
  const [siblingNames, setSiblingNames] = useState<Record<string, string[]>>({});
  const compareKey = JSON.stringify(siblings.map((s) => [s.repo, s.environment]));
  useEffect(() => {
    const pairs = JSON.parse(compareKey) as [string, string][];
    if (pairs.length === 0) return;
    let live = true;
    const targets = pairs.map(([full, env]) => {
      const [o, r] = splitRepo(full);
      return { owner: o, repo: r, environment: env };
    });
    Promise.all(
      targets.map((t) =>
        fetchDeploymentSecrets(t.owner, t.repo, t.environment).then((d) => ({
          env: t.environment,
          names: d?.secrets.map((x) => x.name) ?? [],
        })),
      ),
    ).then((results) => {
      if (!live) return;
      const map: Record<string, string[]> = {};
      for (const res of results) map[res.env] = res.names;
      setSiblingNames(map);
    });
    return () => {
      live = false;
    };
  }, [compareKey]);

  // write sets or overwrites one secret's value on GitHub (write-only), then the
  // backend re-applies the deployment. Returns whether the write reached GitHub,
  // so the dialog closes on a real write even if the redeploy is deferred. The
  // notice reflects whether the change was actually redeployed.
  async function write(name: string, value: string): Promise<boolean> {
    if (!name.trim() || !value) return false;
    setBusy(true);
    setNotice(null);
    const res = await setDeploymentSecrets(owner, repo, environment, [{ key: name.trim(), value }]);
    setBusy(false);
    if (!res.ok) {
      setNotice({ tone: "error", text: "couldn't set that secret — check you're connected and the name is valid and not managed." });
      return false;
    }
    reload();
    setNotice(applyNotice(res, `Saved ${name.trim()}.`));
    return true;
  }

  async function remove(name: string) {
    setBusy(true);
    setNotice(null);
    const res = await deleteDeploymentSecret(owner, repo, environment, name);
    setBusy(false);
    setConfirmRemove(null);
    if (!res.ok) {
      setNotice({ tone: "error", text: `couldn't remove ${name}.` });
      return;
    }
    reload();
    setNotice(applyNotice(res, `Removed ${name}.`));
  }

  if (data === null) {
    return <p className="text-[14px] text-muted">reading secrets from github...</p>;
  }

  const operator = data.secrets.filter((s) => !s.managed);
  const managed = data.secrets.filter((s) => s.managed);
  const configured = new Set(data.secrets.map((s) => s.name));
  // Names a sibling environment has that this one doesn't, grouped by env.
  const compare = Object.entries(siblingNames)
    .map(([env, names]) => ({ env, missing: names.filter((n) => !configured.has(n)) }))
    .filter((row) => row.missing.length > 0);

  return (
    <div className="space-y-5">
      {notice && (
        <div
          className={`rounded-lg border px-4 py-3 text-[13px] ${
            notice.tone === "error"
              ? "border-err/40 bg-err/[0.06] text-err"
              : notice.tone === "warn"
                ? "border-blue/30 bg-blue/[0.06] text-blue"
                : "border-line-strong bg-surface-hover text-cream"
          }`}
        >
          {notice.text}
        </div>
      )}

      {/* header: title + write-only framing + the add action. */}
      <div className="flex flex-col gap-3 sm:flex-row sm:items-start sm:justify-between">
        <div>
          <h3 className="text-[15px] font-semibold text-cream">environment variables</h3>
          <p className="mt-1 max-w-xl text-[13px] leading-6 text-muted">
            github actions is the source of truth. values are write-only — set or overwrite them here; they
            can&apos;t be read back or revealed. saving triggers a redeploy so the running app picks it up.
            deployments created before this feature need one full redeploy from the configure page first.
          </p>
        </div>
        <button
          onClick={() => setDialog({ mode: "add", name: "" })}
          className="shrink-0 self-start rounded-md border border-line-strong bg-surface-hover px-4 py-2 text-[13px] font-medium text-cream transition-colors hover:bg-surface-hover"
        >
          + add variable
        </button>
      </div>

      {/* operator variables: the application's own env vars, first and foremost. */}
      {operator.length === 0 ? (
        <p className="rounded-lg border border-dashed border-line px-4 py-8 text-center text-[13px] text-muted">
          no application variables yet. add one, or pick a missing .env.example key below.
        </p>
      ) : (
        <div className="overflow-x-auto rounded-lg border border-line">
          <table className="w-full min-w-[560px] border-collapse text-left text-[13px]">
            <thead>
              <tr className="border-b border-line text-[11px] text-muted">
                <th className="px-4 py-2.5 font-medium">name</th>
                <th className="px-4 py-2.5 font-medium">value</th>
                <th className="px-4 py-2.5 font-medium">status</th>
                <th className="hidden px-4 py-2.5 font-medium md:table-cell">updated</th>
                <th className="px-4 py-2.5 text-right font-medium">actions</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-line">
              {operator.map((s) => (
                <SecretTableRow
                  key={s.name}
                  secret={s}
                  onEdit={() => setDialog({ mode: "edit", name: s.name })}
                  onRemove={() => setConfirmRemove(s.name)}
                />
              ))}
            </tbody>
          </table>
        </div>
      )}

      {/* .env.example variables not configured on this environment */}
      {data.missing.length > 0 && (
        <div className="rounded-lg border border-line bg-surface px-4 py-3">
          <p className="text-[12px] text-muted">missing from .env.example</p>
          <div className="mt-2 flex flex-wrap gap-2">
            {data.missing.map((name) => (
              <button
                key={name}
                onClick={() => setDialog({ mode: "add", name })}
                className="inline-flex items-center gap-1.5 rounded-md border border-line px-2.5 py-1 font-mono text-[12px] text-cream transition-colors hover:border-line-strong hover:text-cream"
              >
                {name} <span className="text-muted">+ add</span>
              </button>
            ))}
          </div>
        </div>
      )}

      {/* compare: variable names the repo's other environments have but this lacks */}
      {compare.length > 0 && (
        <div className="rounded-lg border border-line bg-surface px-4 py-3">
          <p className="text-[12px] text-muted">in other environments, not here</p>
          <ul className="mt-2 space-y-2">
            {compare.map((row) => (
              <li key={row.env} className="flex flex-wrap items-center gap-2 text-[13px]">
                <Badge tone="info">{row.env}</Badge>
                {row.missing.map((name) => (
                  <button
                    key={name}
                    onClick={() => setDialog({ mode: "add", name })}
                    className="inline-flex items-center gap-1.5 rounded-md border border-line px-2.5 py-1 font-mono text-[12px] text-cream transition-colors hover:border-line-strong hover:text-cream"
                  >
                    {name} <span className="text-muted">+ add</span>
                  </button>
                ))}
              </li>
            ))}
          </ul>
        </div>
      )}

      {/* system-managed connection secrets: set by berth when it configures the
          deploy (server host/user/ssh key + deploy dir). These are NOT application
          variables; they are read-only here and, like all secrets, write-only. */}
      {managed.length > 0 && (
        <details className="overflow-hidden rounded-lg border border-line">
          <summary className="cursor-pointer list-none px-4 py-3 text-[13px] text-muted transition-colors hover:text-cream">
            <span className="font-medium">managed deployment secrets</span> ({managed.length}) — system
            connection secrets, read-only
          </summary>
          <div className="overflow-x-auto border-t border-line">
            <table className="w-full min-w-[480px] border-collapse text-left text-[13px]">
              <tbody className="divide-y divide-line">
                {managed.map((s) => {
                  const updated = secretUpdatedLabel(s.updatedAt);
                  return (
                    <tr key={s.name}>
                      <td className="px-4 py-3 font-mono text-cream">{s.name}</td>
                      <td className="px-4 py-3 text-muted">managed by berth</td>
                      <td className="hidden px-4 py-3 text-right text-muted md:table-cell">
                        {updated ? `updated ${updated}` : ""}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        </details>
      )}

      {dialog && (
        <SecretDialog
          mode={dialog.mode}
          initialName={dialog.name}
          environment={environment}
          busy={busy}
          onSubmit={async (name, value) => {
            const ok = await write(name, value);
            if (ok) setDialog(null);
            return ok;
          }}
          onClose={() => setDialog(null)}
        />
      )}

      {confirmRemove && (
        <ConfirmAction
          title={`remove ${confirmRemove}?`}
          summary={
            <>
              this deletes <span className="text-cream">{confirmRemove}</span> from the github{" "}
              <span className="text-cream">{environment}</span>{" "}environment. deployments that read it will
              lose it on their next run.
            </>
          }
          steps={[`delete the secret ${confirmRemove} from the ${environment} environment on github`]}
          confirmLabel="remove secret"
          destructive
          onConfirm={() => remove(confirmRemove)}
          onCancel={() => setConfirmRemove(null)}
        />
      )}
    </div>
  );
}

// SecretTableRow renders one operator secret as a configuration-table row. GitHub
// secret values are write-only, so the value cell is a fixed write-only marker
// (never a real or masked value); edit overwrites it, delete removes it.
function SecretTableRow({
  secret: s,
  onEdit,
  onRemove,
}: {
  secret: DeploymentSecret;
  onEdit: () => void;
  onRemove: () => void;
}) {
  const updated = secretUpdatedLabel(s.updatedAt);
  return (
    <tr className="align-middle">
      <td className="px-4 py-3 font-mono text-cream">{s.name}</td>
      <td className="px-4 py-3">
        <span className="inline-flex items-center gap-2 font-mono text-[12px] text-muted">
          <span aria-hidden>............</span>
          <span className="text-[11px] text-faint">write-only</span>
        </span>
      </td>
      <td className="px-4 py-3">
        <Badge tone="neutral">configured</Badge>
      </td>
      <td className="hidden px-4 py-3 text-muted md:table-cell">{updated}</td>
      <td className="px-4 py-3">
        <div className="flex items-center justify-end gap-1.5">
          <SecretAction label="edit" onClick={onEdit} />
          <SecretAction label="delete" onClick={onRemove} danger />
        </div>
      </td>
    </tr>
  );
}

// SecretAction is one compact text action in a secret row's actions cell.
function SecretAction({
  label,
  onClick,
  danger = false,
}: {
  label: string;
  onClick: () => void;
  danger?: boolean;
}) {
  return (
    <button
      onClick={onClick}
      className={`rounded-md border px-2.5 py-1 text-[12px] transition-colors ${
        danger
          ? "border-err/40 text-err hover:bg-err/10"
          : "border-line text-muted hover:text-cream"
      }`}
    >
      {label}
    </button>
  );
}

// SecretDialog is the focused add/edit surface. The value is a password field and
// is written straight through to GitHub Actions; the name is read-only when
// editing (rename = delete + add). GitHub values are write-only, so editing means
// overwriting with a new value, not viewing the current one.
function SecretDialog({
  mode,
  initialName,
  environment,
  busy,
  onSubmit,
  onClose,
}: {
  mode: "add" | "edit";
  initialName: string;
  environment: string;
  busy: boolean;
  onSubmit: (name: string, value: string) => Promise<boolean>;
  onClose: () => void;
}) {
  const [name, setName] = useState(initialName);
  const [value, setValue] = useState("");
  const nameInvalid = name.trim() !== "" && !/^[A-Za-z_][A-Za-z0-9_]*$/.test(name.trim());
  // Values are injected as single .env lines, so a newline can't be represented;
  // reject it client-side for fast feedback (the backend rejects it too).
  const valueInvalid = /[\r\n]/.test(value);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") onClose();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 p-3 sm:p-6"
      onClick={onClose}
    >
      <form
        role="dialog"
        aria-modal="true"
        onClick={(e) => e.stopPropagation()}
        onSubmit={async (e) => {
          e.preventDefault();
          if (!name.trim() || !value || nameInvalid || valueInvalid) return;
          await onSubmit(name.trim(), value);
        }}
        className="w-full max-w-md overflow-hidden rounded-lg border border-line bg-surface"
      >
        <div className="flex items-center justify-between gap-3 border-b border-line px-5 py-3">
          <span className="text-[13px] text-cream">
            {mode === "add" ? "add variable" : `edit ${initialName}`}
            <span className="text-faint"> · {environment}</span>
          </span>
          <button
            type="button"
            onClick={onClose}
            className="shrink-0 rounded-md border border-line px-2.5 py-1 text-[12px] text-muted transition-colors hover:text-cream"
          >
            close
          </button>
        </div>
        <div className="space-y-3 p-5">
          <div>
            <label className="text-[12px] text-muted">name</label>
            {mode === "edit" ? (
              <p className="mt-1 font-mono text-[13px] text-cream">{initialName}</p>
            ) : (
              <input
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder="DATABASE_URL"
                spellCheck={false}
                autoCapitalize="off"
                autoCorrect="off"
                autoFocus
                className={`mt-1 w-full ${secretInputCls}`}
              />
            )}
            {nameInvalid && (
              <p className="mt-1 text-[12px] text-err">
                names use letters, digits, and underscores, and can&apos;t start with a digit.
              </p>
            )}
          </div>
          <div>
            <label className="text-[12px] text-muted">
              {mode === "edit" ? "new value" : "value"}
            </label>
            <input
              value={value}
              onChange={(e) => setValue(e.target.value)}
              placeholder="value"
              type="password"
              autoComplete="new-password"
              spellCheck={false}
              autoFocus={mode === "edit"}
              className={`mt-1 w-full ${secretInputCls}`}
            />
            {valueInvalid && (
              <p className="mt-1 text-[12px] text-err">
                values can&apos;t contain line breaks (multiline values aren&apos;t supported).
              </p>
            )}
          </div>
          <p className="text-[12px] leading-6 text-muted">
            {mode === "edit" ? "overwrites" : "sets"} the value on the github{" "}
            <span className="text-cream">{environment}</span>{" "}environment and triggers a redeploy. values
            are write-only and can&apos;t be read back.
          </p>
        </div>
        <div className="flex items-center justify-end gap-2 border-t border-line px-5 py-3">
          <button
            type="button"
            onClick={onClose}
            className="rounded-md border border-line px-4 py-2 text-[13px] text-muted transition-colors hover:text-cream"
          >
            cancel
          </button>
          <button
            type="submit"
            disabled={busy || name.trim() === "" || value === "" || nameInvalid || valueInvalid}
            className="rounded-md border border-line-strong bg-surface-hover px-4 py-2 text-[13px] font-medium text-cream transition-colors hover:bg-surface-hover disabled:cursor-not-allowed disabled:opacity-40"
          >
            {busy ? "saving..." : "save secret"}
          </button>
        </div>
      </form>
    </div>
  );
}

// DashboardsPanel shows each installed monitoring tool. A tool is opened on
// its own domain on the server (the reverse proxy forwards HTTPS and websockets
// to its loopback port), so it works wherever Berth is hosted.
function DashboardsPanel({
  server,
  dashboards,
  active,
  onAddDomain,
}: {
  server: ServerView;
  dashboards: DashboardTool[];
  active: boolean;
  onAddDomain: (server: ServerView, value: DomainFormValue) => void;
}) {
  return (
    <div className="space-y-5">
      {dashboards.map((tool) => (
        <DashboardCard key={tool.id} server={server} tool={tool} active={active} onAddDomain={onAddDomain} />
      ))}
    </div>
  );
}

const hostRe = /^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$/;

// DashboardCard links to the tool's domain when it has one, and otherwise
// offers to create it (through the same confirm-and-stream flow as an app
// domain). For Uptime Kuma it also shows the admin login Berth seeded.
function DashboardCard({
  server,
  tool,
  active,
  onAddDomain,
}: {
  server: ServerView;
  tool: DashboardTool;
  active: boolean;
  onAddDomain: (server: ServerView, value: DomainFormValue) => void;
}) {
  const serverId = server.id;
  // A wildcard is no single address to link to.
  const domain = (server.domains ?? []).find((d) => d.upstream === String(tool.port) && !d.host.startsWith("*."));
  const [host, setHost] = useState("");
  const cleanHost = host.trim().toLowerCase();
  const hostOk = hostRe.test(cleanHost);

  // Uptime Kuma has no public HTTP setup endpoint, so the operator can never
  // guess the admin password. Berth offers to generate one and seed it into
  // its SQLite from inside the container, and shows it here.
  const isKuma = tool.id === "uptime-kuma";
  const [admin, setAdmin] = useState<UptimeKumaAdmin | null>(null);
  const [resetting, setResetting] = useState(false);
  const [showPassword, setShowPassword] = useState(false);

  useEffect(() => {
    if (!isKuma || !active || admin !== null) return;
    const ctrl = new AbortController();
    fetchUptimeKumaAdmin(serverId, ctrl.signal).then((res) => {
      if (!ctrl.signal.aborted) setAdmin(res);
    });
    return () => ctrl.abort();
  }, [isKuma, active, serverId, admin]);

  async function setUpAdmin() {
    if (resetting) return;
    setResetting(true);
    const next = await resetUptimeKumaAdmin(serverId);
    if (next) {
      setAdmin(next);
      setShowPassword(true);
    }
    setResetting(false);
  }

  return (
    <div className="overflow-hidden rounded-lg border border-line bg-surface">
      <div className="flex flex-col gap-3 border-b border-line px-5 py-3.5 sm:flex-row sm:items-center sm:justify-between">
        <div className="min-w-0">
          <span className="flex items-center gap-2.5">
            <span className="h-2 w-2 rounded-full bg-ok" />
            <span className="text-[15px] font-medium text-cream">{tool.label}</span>
            <span className="text-[12px] text-muted">on {server.name}</span>
          </span>
          <p className="mt-1 text-[12.5px] text-muted">{tool.note}</p>
        </div>
        {domain && (
          <a
            href={`https://${domain.host}`}
            target="_blank"
            rel="noopener noreferrer"
            className="flex shrink-0 items-center gap-2 rounded-md bg-cream px-3 py-2 text-[13px] font-medium text-bg transition-opacity hover:opacity-90"
          >
            Open {domain.host} <ExternalLink />
          </a>
        )}
      </div>
      {isKuma && (
        <div className="border-b border-line bg-surface/60 px-5 py-3.5">
          {admin === null ? (
            <p className="text-[12.5px] text-muted">Reading the admin login…</p>
          ) : admin.hasAdmin ? (
            <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
              <div className="min-w-0 text-[12.5px] leading-6 text-body">
                <p className="text-muted">
                  Log in with these. Berth generated them and seeded them into Uptime Kuma.
                </p>
                <p className="mt-1 flex flex-wrap items-center gap-x-4 gap-y-1 font-mono text-[13px]">
                  <span>
                    <span className="text-muted">username</span>{" "}
                    <span className="select-all text-cream">{admin.username}</span>
                  </span>
                  <span>
                    <span className="text-muted">password</span>{" "}
                    <span className="select-all text-cream">
                      {showPassword ? admin.password : "•".repeat(admin.password.length)}
                    </span>
                  </span>
                  <button
                    onClick={() => setShowPassword((v) => !v)}
                    className="rounded-md border border-line px-2 py-0.5 text-[11.5px] text-muted transition-colors hover:border-line-strong hover:text-cream"
                  >
                    {showPassword ? "hide" : "show"}
                  </button>
                </p>
              </div>
              <button
                onClick={() => void setUpAdmin()}
                disabled={resetting}
                className="shrink-0 rounded-md border border-line px-3 py-1.5 text-[12px] text-muted transition-colors hover:border-line-strong hover:text-cream disabled:opacity-50"
              >
                {resetting ? "Regenerating…" : "Regenerate"}
              </button>
            </div>
          ) : (
            <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
              <p className="text-[12.5px] leading-6 text-body">
                Uptime Kuma has no admin yet, and no API to create one. Berth can generate a login, seed it
                into the container, and show it here.
              </p>
              <button
                onClick={() => void setUpAdmin()}
                disabled={resetting}
                className="shrink-0 rounded-md border border-line-strong bg-surface-hover px-4 py-2 text-[12.5px] font-medium text-cream transition-colors hover:bg-surface-hover disabled:opacity-50"
              >
                {resetting ? "Setting up…" : "Set up admin"}
              </button>
            </div>
          )}
        </div>
      )}
      {!domain && (
        <form
          className="space-y-3 px-5 py-4"
          onSubmit={(e) => {
            e.preventDefault();
            if (hostOk) onAddDomain(server, { host: cleanHost, aliases: [], upstream: String(tool.port), email: "", staging: false });
          }}
        >
          <p className="text-[13px] leading-6 text-body">
            {`${tool.label} only listens inside the server. `}Give it a domain and the server&apos;s proxy serves it over
            HTTPS. First add a DNS <span className="text-cream">A record</span> for the domain pointing at{" "}
            <span className="data text-cream">{server.ip}</span>.
          </p>
          <div className="flex flex-col gap-2 sm:flex-row">
            <input
              value={host}
              onChange={(e) => setHost(e.target.value)}
              placeholder="status.example.com"
              aria-label={`Domain for ${tool.label}`}
              className="flex-1 rounded-md border border-line bg-surface-2 px-3 py-2 text-[13px] text-cream placeholder:text-faint focus:border-line-strong focus:outline-none"
            />
            <button
              type="submit"
              disabled={!hostOk}
              className="rounded-md bg-cream px-4 py-2 text-[13px] font-medium text-bg transition-opacity hover:opacity-90 disabled:cursor-not-allowed disabled:bg-surface-2 disabled:text-muted"
            >
              Put {tool.label}{" "}on this domain
            </button>
          </div>
        </form>
      )}
    </div>
  );
}

// RunWalkthrough fetches the open deployment's latest GitHub Actions run and
// renders its jobs and steps with live status, polling while the run is in
// progress and stopping once it completes.
function RunWalkthrough({
  owner,
  repo,
  branch,
  environment,
  latestStatus,
}: {
  owner: string;
  repo: string;
  branch: string;
  environment: string;
  latestStatus?: RunStatus;
}) {
  const [steps, setSteps] = useState<RunSteps | null>(null);
  // null = not read yet; the effect resolves it on mount and on each poll.
  const enabled = Boolean(owner && repo && branch);

  useEffect(() => {
    if (!enabled) return;
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | undefined;

    async function tick() {
      const ctrl = new AbortController();
      const res = await fetchRunSteps(owner, repo, branch, environment, ctrl.signal);
      if (cancelled) return;
      setSteps(res);
      // Keep polling only while the run is still going; stop once it completes.
      if (runActive(res)) timer = setTimeout(tick, STEP_POLL_MS);
    }

    void tick();
    return () => {
      cancelled = true;
      if (timer) clearTimeout(timer);
    };
    // latestStatus is included so a refresh that flips the run back to running
    // (a new deploy) restarts polling.
  }, [enabled, owner, repo, branch, environment, latestStatus]);

  if (enabled && steps === null) {
    return <p className="mt-4 text-[13px] text-muted">reading the latest workflow run…</p>;
  }
  if (!steps || (!steps.runUrl && steps.jobs.length === 0)) {
    return (
      <p className="mt-4 rounded-lg border border-dashed border-line px-5 py-8 text-center text-[13px] text-muted">
        no workflow run found for {branch} yet. push to {branch}{" "}or trigger the deploy workflow and the
        steps show up here.
      </p>
    );
  }

  const active = runActive(steps);
  return (
    <div className="mt-4 space-y-4">
      <div className="flex items-center gap-3 text-[12.5px]">
        <span className={`flex items-center gap-2 ${active ? "text-cream" : "text-muted"}`}>
          <span className={`h-1.5 w-1.5 rounded-full ${active ? "animate-pulse bg-warn" : "bg-muted"}`} />
          {active ? "run in progress, refreshing every few seconds" : "run finished"}
        </span>
        {steps.runUrl && (
          <a
            href={steps.runUrl}
            target="_blank"
            rel="noopener noreferrer"
            className="ml-auto flex items-center gap-1.5 text-muted transition-colors hover:text-cream"
          >
            <GithubMark /> view on github <ExternalLink />
          </a>
        )}
      </div>

      {steps.jobs.length === 0 ? (
        <p className="text-[13px] text-muted">the run has no jobs reported yet.</p>
      ) : (
        <div className="space-y-4">
          {steps.jobs.map((job, ji) => (
            <JobPanel key={job.jobId || ji} owner={owner} repo={repo} job={job} />
          ))}
        </div>
      )}
    </div>
  );
}

// JobPanel renders one job of the run: its steps with live status, and an
// expandable log of what the job printed so the operator can read what worked
// and what failed without leaving the page. A failed job opens by default so the
// error is visible immediately. The log loads lazily the first time the panel
// opens (and only setting state inside the resolved fetch, never synchronously
// in the effect body).
function JobPanel({ owner, repo, job }: { owner: string; repo: string; job: RunJob }) {
  const failed = job.conclusion === "failure" || job.conclusion === "timed_out";
  const [open, setOpen] = useState(failed);
  const [log, setLog] = useState<string[] | null>(null); // null = not loaded, [] = loaded empty

  useEffect(() => {
    if (!open || log !== null || !job.jobId) return;
    const ctrl = new AbortController();
    fetchJobLogs(owner, repo, job.jobId, ctrl.signal).then((lines) => {
      if (!ctrl.signal.aborted) setLog(lines);
    });
    return () => ctrl.abort();
  }, [open, log, owner, repo, job.jobId]);

  return (
    <div className="overflow-hidden rounded-lg border border-line bg-surface">
      <button
        onClick={() => setOpen((v) => !v)}
        className="flex w-full items-center gap-3 border-b border-line px-5 py-3.5 text-left"
        aria-expanded={open}
      >
        <ChevronRight className={`text-muted transition-transform ${open ? "rotate-90" : ""}`} />
        <StepIcon status={job.status} conclusion={job.conclusion} />
        <span className="flex-1 text-[14px] font-medium text-cream">{job.name}</span>
        <StepStatusLabel status={job.status} conclusion={job.conclusion} />
        {job.htmlUrl && (
          <a
            href={job.htmlUrl}
            target="_blank"
            rel="noopener noreferrer"
            onClick={(e) => e.stopPropagation()}
            className="text-muted transition-colors hover:text-cream"
            aria-label={`open job ${job.name} on github`}
          >
            <ExternalLink />
          </a>
        )}
      </button>

      <ol className="divide-y divide-line">
        {job.steps.map((s, si) => (
          <li key={si} className="flex items-center gap-3 px-5 py-2.5 text-[13px]">
            <StepIcon status={s.status} conclusion={s.conclusion} />
            <span className="flex-1 text-body">{s.name}</span>
            <StepStatusLabel status={s.status} conclusion={s.conclusion} />
          </li>
        ))}
        {job.steps.length === 0 && (
          <li className="px-5 py-2.5 text-[12.5px] text-muted">no steps reported yet</li>
        )}
      </ol>

      {open && (
        <div className="border-t border-line">
          <div className="flex items-center justify-between px-5 py-2.5">
            <span className="flex items-center gap-2 text-[12px] text-muted">
              <Terminal className="text-faint" />{" "}job log
            </span>
            <button
              onClick={() => setLog(null)}
              className="flex items-center gap-1.5 text-[12px] text-cream transition-colors hover:text-cream"
            >
              <Refresh />{" "}refresh
            </button>
          </div>
          <div className="max-h-80 overflow-y-auto overscroll-contain bg-black/40 px-5 py-4 font-mono text-[12px] leading-6">
            <JobLogLines lines={log} />
          </div>
        </div>
      )}
    </div>
  );
}

// JobLogLines renders a job's raw log: each line leads with its emphasised date
// and time, GitHub's ##[group] markers become muted section labels, and
// ##[error]/##[warning] lines are coloured so a failure stands out.
function JobLogLines({ lines }: { lines: string[] | null }) {
  if (lines === null) return <p className="text-muted">reading the job log…</p>;
  if (lines.length === 0) return <p className="text-muted">no log output for this job.</p>;
  return (
    <>
      {lines.map((raw, i) => {
        const { ts, text } = splitLogTimestamp(raw);
        const { kind, text: clean } = classifyJobLogLine(text);
        if (kind === "group" && clean === "") return null; // drop endgroup markers
        const tone =
          kind === "error"
            ? "text-err"
            : kind === "warning"
              ? "text-warn"
              : kind === "group"
                ? "text-muted font-semibold text-[11px]"
                : kind === "command"
                  ? "text-blue"
                  : "text-body";
        return (
          <p key={i} className={`whitespace-pre-wrap break-words ${tone}`}>
            {ts && <span className="mr-3 select-none font-semibold text-cream">{formatLogTimestamp(ts)}</span>}
            {clean}
          </p>
        );
      })}
    </>
  );
}

// LogsViewer shows container logs in a dark, scrollable terminal panel. By
// default it reads only this deployment's containers (its app and whatever its
// compose file runs beside it), labelled by service. Admins can switch to the
// whole server, where berth's containers read "<repo> · <env> · <service>" and
// anything berth did not deploy is marked as such.
function LogsViewer({
  owner,
  repo,
  environment,
  serverId,
  ready,
  isAdmin,
}: {
  owner: string;
  repo: string;
  environment: string;
  serverId: string;
  ready: boolean;
  isAdmin: boolean;
}) {
  type Scope = "deployment" | "server";
  const [scope, setScope] = useState<Scope>("deployment");
  // null = not read yet (shows "reading…"); [] = read, but nothing found.
  const [containers, setContainers] = useState<ContainerLog[] | null>(null);
  const [refreshing, setRefreshing] = useState(false);
  // The picked container's docker name; "" shows them all, each under its label.
  const [picked, setPicked] = useState("");
  const scrollRef = useRef<HTMLDivElement>(null);

  const load = useCallback(
    (which: Scope, signal?: AbortSignal) =>
      which === "server"
        ? fetchServerLogs(serverId, 200, signal)
        : fetchDeploymentLogs(owner, repo, environment, 200, signal),
    [owner, repo, environment, serverId],
  );

  // Read when nothing is loaded for the current scope. setState only happens
  // once the fetch resolves, so the effect never sets state synchronously.
  useEffect(() => {
    if (!ready || containers !== null) return;
    const ctrl = new AbortController();
    load(scope, ctrl.signal).then((res) => {
      if (!ctrl.signal.aborted) setContainers(res ?? []);
    });
    return () => ctrl.abort();
  }, [ready, containers, scope, load]);

  async function refresh() {
    if (!ready || refreshing) return;
    setRefreshing(true);
    const res = await load(scope);
    setContainers(res ?? []);
    setRefreshing(false);
  }

  function switchScope(next: Scope) {
    if (next === scope) return;
    setScope(next);
    setPicked("");
    setContainers(null);
  }

  useEffect(() => {
    scrollRef.current?.scrollTo({ top: scrollRef.current.scrollHeight });
  }, [containers, picked]);

  const shown = (containers ?? []).filter((c) => picked === "" || c.name === picked);
  const pickedLabel = containers?.find((c) => c.name === picked)?.label ?? "";
  const chip = (active: boolean) =>
    `rounded-md px-3 py-1 text-[12px] font-medium transition-colors ${
      active ? "bg-surface-hover text-cream" : "text-muted hover:bg-surface-2 hover:text-cream"
    }`;

  return (
    <div className="mt-4 overflow-hidden rounded-lg border border-line bg-black/40">
      <div className="flex items-center justify-between gap-3 border-b border-line px-5 py-3">
        <span className="flex items-center gap-2 text-[12.5px] text-muted">
          <Terminal className="text-faint" />{" "}
          {picked !== "" ? pickedLabel : scope === "server" ? "every container on this server" : "this deployment"}{" "}
          · last 200 lines
        </span>
        <span className="flex items-center gap-2">
          {isAdmin && (
            <span className="inline-flex items-center gap-1 rounded-lg border border-line bg-surface p-1">
              <button onClick={() => switchScope("deployment")} className={chip(scope === "deployment")}>
                deployment
              </button>
              <button onClick={() => switchScope("server")} className={chip(scope === "server")}>
                whole server
              </button>
            </span>
          )}
          <button
            onClick={() => void refresh()}
            disabled={refreshing || !ready}
            className="flex items-center gap-1.5 rounded-md border border-line px-2.5 py-1 text-[12px] text-cream transition-colors hover:bg-surface-hover disabled:opacity-50"
          >
            <Refresh className={refreshing ? "animate-spin" : ""} /> {refreshing ? "reading…" : "refresh"}
          </button>
        </span>
      </div>
      {/* Container chips: "all" plus one per container, by readable label. */}
      {containers && containers.length > 1 && (
        <div className="flex flex-wrap items-center gap-x-3 gap-y-2 border-b border-line px-5 py-3">
          <span className="text-[11px] font-medium text-muted">{scope === "server" ? "container" : "service"}</span>
          <span className="inline-flex flex-wrap items-center gap-1 rounded-lg border border-line bg-surface p-1">
            <button onClick={() => setPicked("")} className={chip(picked === "")}>
              all
            </button>
            {containers.map((c) => (
              <button
                key={c.name}
                onClick={() => setPicked(c.name)}
                title={c.managed ? c.name : `${c.name} · not deployed by berth`}
                className={chip(picked === c.name)}
              >
                <span className={c.managed ? "" : "italic"}>{c.label}</span>
                {c.state !== "running" && <span className="ml-1.5 text-[10.5px] text-faint">{c.state}</span>}
              </button>
            ))}
          </span>
        </div>
      )}
      <div
        ref={scrollRef}
        className="h-72 overflow-y-auto overscroll-contain px-5 py-4 font-mono text-[12px] leading-6"
      >
        {!ready ? (
          <p className="text-muted">this server is not set up yet, so it has no container logs.</p>
        ) : containers === null ? (
          <p className="text-muted">reading container logs…</p>
        ) : containers.length === 0 ? (
          <p className="text-muted">
            {scope === "server"
              ? "nothing is running on this server."
              : "no containers found for this deployment yet. once it has deployed, its output shows here."}
          </p>
        ) : (
          shown.map((c) => (
            <div key={c.name} className="mt-3 first:mt-0">
              {picked === "" && (
                <p className="text-[11px] font-semibold text-cream" title={c.name}>
                  {c.label}
                  {c.state !== "running" && <span className="ml-2 font-normal text-faint">{c.state}</span>}
                  {!c.managed && <span className="ml-2 font-normal text-faint">not deployed by berth</span>}
                </p>
              )}
              {c.lines.length === 0 ? (
                <p className="text-muted">no output yet.</p>
              ) : (
                c.lines.map((line, i) => {
                  const { ts, text } = splitLogTimestamp(line);
                  return (
                    <p key={i} className="whitespace-pre-wrap break-words text-body">
                      {ts && (
                        <span className="mr-3 select-none font-semibold text-cream">{formatLogTimestamp(ts)}</span>
                      )}
                      {text}
                    </p>
                  );
                })
              )}
            </div>
          ))
        )}
      </div>
    </div>
  );
}


type DomainStream =
  | { server: ServerView; mode: "add"; value: DomainFormValue; deployment?: Deployment }
  | { server: ServerView; mode: "remove"; host: string; deployment?: Deployment };

// deploymentRef is the owner/repo/environment a deployment's routes are keyed by.
function deploymentRef(d: Deployment) {
  const [owner, repo] = splitRepo(d.repo);
  return { owner, repo, environment: d.environment };
}

// domainStreamUrl picks the route a domain change streams from: the
// deployment's own (a POST) when it came from a deployment, otherwise the admin
// server route (an EventSource GET).
function domainStreamUrl(t: DomainStream): string {
  if (t.deployment) {
    const base = `/api/deployments/${deploymentPath(deploymentRef(t.deployment))}/domains`;
    return t.mode === "add" ? base : `${base}/remove`;
  }
  if (t.mode === "remove") return `/api/servers/${t.server.id}/domains/remove?host=${encodeURIComponent(t.host)}`;
  const qs = new URLSearchParams();
  qs.set("host", t.value.host);
  if (t.value.upstream) qs.set("upstream", t.value.upstream);
  if (t.value.aliases.length) qs.set("aliases", t.value.aliases.join(","));
  if (t.value.email) qs.set("email", t.value.email);
  if (t.value.staging) qs.set("staging", "1");
  if (t.value.replaceDns) qs.set("replaceDns", "1");
  return `/api/servers/${t.server.id}/domains/add?${qs.toString()}`;
}

// domainStreamBody is the POST body for a deployment's domain change; undefined
// keeps StreamLog in GET mode for the admin server route.
function domainStreamBody(t: DomainStream): unknown {
  if (!t.deployment) return undefined;
  if (t.mode === "remove") return { host: t.host };
  return {
    host: t.value.host,
    aliases: t.value.aliases,
    email: t.value.email,
    staging: t.value.staging,
    upstream: t.value.upstream,
    replaceDns: Boolean(t.value.replaceDns),
  };
}

// Splits an "owner/repo" string into its parts for the run-steps fetch.
function splitRepo(full: string): [string, string] {
  const slash = full.indexOf("/");
  if (slash < 0) return ["", full];
  return [full.slice(0, slash), full.slice(slash + 1)];
}

function RunStrip({ runs }: { runs: DeployRun[] }) {
  return (
    <span className="hidden items-center gap-1 md:flex" title="recent deploys">
      {runs.map((r, i) => (
        <span
          key={`${r.runUrl || r.sha}:${i}`}
          className={`h-5 w-1.5 rounded-sm ${runColor[r.status]} ${
            r.status === "running" ? "animate-pulse" : ""
          }`}
        />
      ))}
    </span>
  );
}

function BigMetric({ label, value }: { label: string; value: string }) {
  return (
    <div className="bg-surface px-5 py-4">
      <p className="text-[12px] text-muted first-letter:uppercase">{label}</p>
      <p className="mt-1.5 text-[18px] font-semibold text-cream">{value}</p>
    </div>
  );
}

function DeployStatusBadge({ status }: { status?: RunStatus }) {
  if (!status) {
    return (
      <span className="flex h-11 w-11 items-center justify-center rounded-full border border-line text-muted">
        <CircleDot />
      </span>
    );
  }
  if (status === "success") {
    return (
      <span className="flex h-11 w-11 items-center justify-center rounded-full border border-ok/40 text-ok">
        <CircleCheck />
      </span>
    );
  }
  if (status === "failed") {
    return (
      <span className="flex h-11 w-11 items-center justify-center rounded-full border border-err/40 text-err">
        <CircleX />
      </span>
    );
  }
  return (
    <span className="flex h-11 w-11 items-center justify-center rounded-full border border-line-strong text-cream">
      <CircleDot className="animate-pulse" />
    </span>
  );
}

function RunRow({ run }: { run: DeployRun }) {
  const tone = run.status === "success" ? "ok" : run.status === "failed" ? "err" : "warn";
  return (
    <li className="flex items-center gap-3 px-5 py-3 text-[13px]">
      <span className={`h-1.5 w-1.5 shrink-0 rounded-full ${runColor[run.status]}`} />
      {run.commitUrl ? (
        <a
          href={run.commitUrl}
          target="_blank"
          rel="noopener noreferrer"
          className="shrink-0 font-mono text-cream transition-colors hover:text-cream hover:underline"
        >
          {run.sha}
        </a>
      ) : (
        <code className="shrink-0 text-cream">{run.sha}</code>
      )}
      <span className="min-w-0 flex-1 truncate text-body">{run.message}</span>
      <Badge tone={tone}>{run.status}</Badge>
      <span className="w-16 text-right text-muted">{run.duration}</span>
      <span className="hidden w-16 text-right text-muted sm:inline">{run.when}</span>
      {run.runUrl ? (
        <a
          href={run.runUrl}
          target="_blank"
          rel="noopener noreferrer"
          className="shrink-0 text-muted transition-colors hover:text-cream"
          aria-label={`open run ${run.sha} on github`}
        >
          <ExternalLink />
        </a>
      ) : (
        <span className="w-3.5 shrink-0" />
      )}
    </li>
  );
}

// ReleaseRow renders one entry of a deployment's release history: its status
// (overlaid live from the matching Actions run when available), the deployed
// commit, the environment, who triggered it, and when. Read-only; rollback
// actions come in a later phase.
function ReleaseRow({ release }: { release: Release }) {
  const hasSHA = release.sha && release.sha !== "n/a";
  return (
    <li className="flex items-center gap-3 px-5 py-3 text-[13px]">
      <span className={`h-1.5 w-1.5 shrink-0 rounded-full ${releaseColor[release.status]}`} />
      {hasSHA ? (
        <code className="shrink-0 font-mono text-cream">{release.sha}</code>
      ) : (
        <span className="w-14 shrink-0 text-muted">n/a</span>
      )}
      <span className="min-w-0 flex-1 truncate text-body">{release.environment}</span>
      <Badge tone={releaseTone[release.status]}>{release.status}</Badge>
      {release.actor && (
        <span className="hidden text-muted sm:inline">{release.actor}</span>
      )}
      <span className="w-16 text-right text-muted">{release.when}</span>
      {release.runUrl ? (
        <a
          href={release.runUrl}
          target="_blank"
          rel="noopener noreferrer"
          className="shrink-0 text-muted transition-colors hover:text-cream"
          aria-label={`open the run for release ${release.sha} on github`}
        >
          <ExternalLink />
        </a>
      ) : (
        <span className="w-3.5 shrink-0" />
      )}
    </li>
  );
}

// StepIcon maps GitHub's run/step status + conclusion to a status dot/check.
function StepIcon({ status, conclusion }: { status: GithubStatus; conclusion: GithubConclusion }) {
  if (status === "completed") {
    if (conclusion === "success")
      return <CircleCheck className="shrink-0 text-ok" />;
    if (conclusion === "failure" || conclusion === "timed_out")
      return <CircleX className="shrink-0 text-err" />;
    // cancelled / skipped / other
    return <CircleDot className="shrink-0 text-muted" />;
  }
  if (status === "in_progress")
    return <CircleDot className="shrink-0 animate-pulse text-warn" />;
  // queued / unknown
  return <CircleDot className="shrink-0 text-faint" />;
}

// StepStatusLabel is the short, plain-English status next to a job/step.
function StepStatusLabel({ status, conclusion }: { status: GithubStatus; conclusion: GithubConclusion }) {
  let label: string;
  let cls: string;
  if (status === "completed") {
    if (conclusion === "success") {
      label = "done";
      cls = "text-ok";
    } else if (conclusion === "failure" || conclusion === "timed_out") {
      label = "failed";
      cls = "text-err";
    } else if (conclusion === "skipped") {
      label = "skipped";
      cls = "text-muted";
    } else if (conclusion === "cancelled") {
      label = "cancelled";
      cls = "text-muted";
    } else {
      label = "done";
      cls = "text-muted";
    }
  } else if (status === "in_progress") {
    label = "running";
    cls = "text-warn";
  } else if (status === "queued") {
    label = "queued";
    cls = "text-faint";
  } else {
    label = "waiting";
    cls = "text-faint";
  }
  return <span className={`shrink-0 text-[12px] ${cls}`}>{label}</span>;
}
