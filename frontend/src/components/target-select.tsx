"use client";

import { useEffect, useState } from "react";
import { ChevronDown, Plus } from "@/components/icons";
import type { ServerView } from "@/lib/servers";
import { envRank } from "@/lib/status";

export type Pick = { environment?: string; serverId: string };

type Target = { environment: string; serverId: string; source: string; rule?: string };
type RepoTargets = {
  clientId: string;
  clientName: string;
  permission: string;
  targets: Target[];
  unassigned?: string[]; // the repo's GitHub environments with no server yet
};

const field =
  "w-full rounded-md border border-line bg-bg px-2.5 py-1.5 text-[13px] text-cream outline-none placeholder:text-faint focus:border-line-strong";

// TargetSelect is the deploy bar's "where": the repo's environments (the
// GitHub environment the deploy runs in), each showing the server it runs on.
// Names follow the repo's own spelling, so a repo's "prod" is listed under the
// admins' "production" rule. The repo's GitHub environments without a server
// are listed too; admins can give one a server, or add a new environment,
// right here, which saves the rule for everyone.
export function TargetSelect({
  repo,
  servers,
  isAdmin,
  value,
  onChange,
}: {
  repo: string; // owner/name
  servers: ServerView[];
  isAdmin: boolean;
  value: Pick | null;
  onChange: (p: Pick | null) => void;
}) {
  const [open, setOpen] = useState(false);
  const [state, setState] = useState<{ repo: string; data: RepoTargets | null } | null>(null);
  const [reload, setReload] = useState(0);
  // Admin, inline: which environment is getting a server ("" = a new one).
  const [assigning, setAssigning] = useState<string | null>(null);
  const [newName, setNewName] = useState("");
  const [newServer, setNewServer] = useState("");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    const ctrl = new AbortController();
    const [owner, name] = repo.split("/");
    fetch(`/api/repos/${encodeURIComponent(owner)}/${encodeURIComponent(name)}/targets`, {
      cache: "no-store",
      signal: ctrl.signal,
    })
      .then((r) => (r.ok ? r.json() : null))
      .then((data: RepoTargets | null) => {
        if (ctrl.signal.aborted) return;
        setState({ repo, data });
        // One environment and nothing else to set up means there is nothing to choose.
        const ts = data?.targets ?? [];
        if (reload === 0 && ts.length === 1 && !(data?.unassigned?.length ?? 0)) {
          onChange({ environment: ts[0].environment, serverId: ts[0].serverId });
        }
      })
      .catch(() => {
        if (!ctrl.signal.aborted) setState({ repo, data: null });
      });
    return () => ctrl.abort();
    // onChange is a setter from the parent; re-running on it would refetch.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [repo, reload]);

  const loading = state?.repo !== repo;
  const data = loading ? null : (state?.data ?? null);
  const byId = new Map(servers.map((s) => [s.id, s]));
  const targets = [...(data?.targets ?? [])].sort(
    (a, b) => envRank(a.environment) - envRank(b.environment) || a.environment.localeCompare(b.environment),
  );
  const unassigned = data?.unassigned ?? [];
  // A client's server only runs that client's code, admins included, so only
  // shared servers and this project's client's own are offered.
  const readyServers = servers.filter(
    (s) => s.status === "ready" && (!s.clientId || s.clientId === data?.clientId),
  );
  const nameOf = (id: string) => byId.get(id)?.name ?? "unknown server";

  const label = loading
    ? "Loading environments…"
    : value?.environment
      ? value.environment
      : targets.length > 0 || unassigned.length > 0 || isAdmin
        ? "Choose an environment…"
        : "No environments set up";

  const nothing = !loading && targets.length === 0 && !isAdmin;

  // Saves "environment -> server" for this project's client, then selects it.
  async function assign(environment: string, serverId: string) {
    if (!data) return;
    setSaving(true);
    setError(null);
    try {
      const resp = await fetch(
        `/api/admin/clients/${encodeURIComponent(data.clientId)}/environments/${encodeURIComponent(environment)}`,
        { method: "PUT", headers: { "content-type": "application/json" }, body: JSON.stringify({ serverId }) },
      );
      if (!resp.ok) {
        const body = (await resp.json().catch(() => null)) as { error?: string } | null;
        setError(body?.error ?? `couldn't save (${resp.status})`);
        return;
      }
      onChange({ environment, serverId });
      setAssigning(null);
      setNewName("");
      setNewServer("");
      setOpen(false);
      setReload((n) => n + 1);
    } catch {
      setError("couldn't reach Berth");
    } finally {
      setSaving(false);
    }
  }

  const serverPicker = (env: string) => (
    <form
      className="flex items-center gap-2 px-3 pb-2"
      onSubmit={(e) => {
        e.preventDefault();
        const name = env || newName.trim();
        if (name && newServer) void assign(name, newServer);
      }}
    >
      {env === "" && (
        <input autoFocus className={field} placeholder="name, e.g. qa" value={newName} onChange={(e) => setNewName(e.target.value)} />
      )}
      <select className={field} value={newServer} onChange={(e) => setNewServer(e.target.value)}>
        <option value="">server…</option>
        {readyServers.map((s) => (
          <option key={s.id} value={s.id}>
            {s.name}
          </option>
        ))}
      </select>
      <button
        disabled={saving || !newServer || (env === "" && !newName.trim())}
        className="shrink-0 rounded-md bg-cream px-2.5 py-1.5 text-[12px] font-semibold text-bg disabled:opacity-50"
      >
        {saving ? "Saving…" : "Save"}
      </button>
    </form>
  );

  return (
    <div className="relative w-full sm:w-auto">
      <button
        type="button"
        onClick={() => !loading && !nothing && setOpen((o) => !o)}
        disabled={loading || nothing}
        title={nothing ? "Ask an admin to set up an environment for this project under Access." : undefined}
        className="flex w-full items-center justify-between gap-2 rounded-md border border-line bg-surface px-3 py-2.5 text-[13px] transition-colors hover:border-line-strong focus:border-line-strong focus:outline-none disabled:opacity-60 sm:min-w-[17rem] sm:py-2"
      >
        <span className="flex min-w-0 items-baseline gap-2">
          <span className={value?.environment ? "text-cream" : "text-muted"}>{label}</span>
          {value?.environment && <span className="truncate text-[12px] text-muted">on {nameOf(value.serverId)}</span>}
        </span>
        <ChevronDown className={`shrink-0 text-muted transition-transform ${open ? "rotate-180" : ""}`} />
      </button>
      {nothing && (
        <p className="mt-1.5 text-[12px] text-muted sm:absolute sm:right-0 sm:top-full sm:w-72 sm:text-right">
          {unassigned.length > 0
            ? `${unassigned.join(", ")} ${unassigned.length === 1 ? "has" : "have"} no server yet. Ask an admin to give ${unassigned.length === 1 ? "it" : "them"} one.`
            : "No environment is set up for this project yet. Ask an admin to add one."}
        </p>
      )}

      {open && (
        <>
          <div className="fixed inset-0 z-10" onClick={() => setOpen(false)} />
          <div className="absolute bottom-full left-0 right-0 z-20 mb-1 max-h-96 overflow-y-auto rounded-lg border border-line bg-surface py-1 shadow-xl sm:min-w-[20rem]">
            {error && <p className="mx-3 my-2 rounded-md bg-err/10 px-2 py-1.5 text-[12px] text-err">{error}</p>}
            {targets.length > 0 && (
              <p className="px-3 pb-1 pt-2 text-[11px] font-medium text-faint">
                {data?.clientName ? `${data.clientName} environments` : "Environments"}
              </p>
            )}
            {targets.map((t) => {
              const srv = byId.get(t.serverId);
              const usable = srv?.status === "ready";
              const active = value?.environment === t.environment && value.serverId === t.serverId;
              return (
                <button
                  key={t.environment}
                  type="button"
                  disabled={!usable}
                  onClick={() => {
                    onChange({ environment: t.environment, serverId: t.serverId });
                    setOpen(false);
                  }}
                  className={`flex w-full items-center justify-between gap-3 px-3 py-2 text-left text-[13px] transition-colors disabled:opacity-50 ${
                    active ? "bg-surface-hover text-cream" : "text-body hover:bg-surface-hover hover:text-cream"
                  }`}
                >
                  <span className="font-medium">{t.environment}</span>
                  <span className="text-right text-[12px] text-muted">
                    runs on {srv ? srv.name : "an unknown server"}
                    {srv && !usable ? " · not ready" : ""}
                    {t.rule ? ` · ${t.rule} rule` : ""}
                  </span>
                </button>
              );
            })}

            {unassigned.length > 0 && (
              <>
                <p className="border-t border-line px-3 pb-1 pt-2 text-[11px] font-medium text-faint">On GitHub, no server yet</p>
                {unassigned.map((env) => (
                  <div key={env}>
                    <button
                      type="button"
                      disabled={!isAdmin}
                      onClick={() => {
                        setAssigning(assigning === env ? null : env);
                        setNewServer("");
                        setError(null);
                      }}
                      className="flex w-full items-center justify-between gap-3 px-3 py-2 text-left text-[13px] text-body transition-colors hover:bg-surface-hover hover:text-cream disabled:hover:bg-transparent disabled:hover:text-body"
                    >
                      <span className="font-medium">{env}</span>
                      <span className="text-[12px] text-muted">{isAdmin ? "choose its server" : "ask an admin for a server"}</span>
                    </button>
                    {isAdmin && assigning === env && serverPicker(env)}
                  </div>
                ))}
              </>
            )}

            {isAdmin && (
              <div className="border-t border-line">
                <button
                  type="button"
                  onClick={() => {
                    setAssigning(assigning === "" ? null : "");
                    setNewServer("");
                    setError(null);
                  }}
                  className="flex w-full items-center gap-2 px-3 py-2 text-left text-[13px] text-body transition-colors hover:bg-surface-hover hover:text-cream"
                >
                  <Plus />
                  New environment…
                </button>
                {assigning === "" &&
                  (readyServers.length === 0 ? (
                    <p className="px-3 pb-2 text-[12px] text-muted">No ready server for this project yet.</p>
                  ) : (
                    serverPicker("")
                  ))}
              </div>
            )}
          </div>
        </>
      )}
    </div>
  );
}
