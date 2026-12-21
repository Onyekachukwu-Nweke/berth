import type { DomainFormValue } from "@/components/server-domains";

// The exact artifacts configuring a domain writes and runs on the server: the
// two nginx vhost configs (plain http, then http with TLS), the setup script,
// and where the config lives. Mirrors the backend DomainArtifacts JSON. The
// confirmation gate previews this so nothing reaches the server unseen.
export type DomainPreview = {
  proxy: "nginx" | "traefik";
  sitePath: string;
  httpConfig: string;
  tlsConfig: string;
  staticPath?: string;
  script: string;
  // What adding the domain does about each name's DNS record.
  dns?: DnsStep[] | null;
};

// One name's DNS plan: berth creates or replaces its record in a connected
// zone, it already points here, the server's base domain covers it, it must be
// pointed by hand, or it points elsewhere and adding is refused (conflict).
export type DnsStep = {
  name: string;
  action: "create" | "replace" | "ready" | "covered" | "manual" | "conflict";
  detail: string;
};

// dnsConflicts are the plan's names that stop the domain being added.
export function dnsConflicts(p: DomainPreview | null): DnsStep[] {
  return (p?.dns ?? []).filter((s) => s.action === "conflict");
}

// previewKey identifies what a preview was fetched for, so a stale one (for
// another host, or before replacing DNS was chosen) is never shown.
export function previewKey(v: DomainFormValue): string {
  return `${v.host}${v.replaceDns ? "|replace" : ""}`;
}

// formatDomainPreview lays the artifacts out as one reviewable block: the
// config files with their paths, then the script.
export function formatDomainPreview(p: DomainPreview): string {
  const dns = (p.dns ?? []).length ? `# dns\n${(p.dns ?? []).map((s) => `${s.action}: ${s.detail}`).join("\n")}\n\n` : "";
  if (p.proxy === "traefik") {
    return `${dns}# ${p.sitePath} (route)\n${p.httpConfig}\n# ${p.staticPath} (traefik static config)\n${p.tlsConfig}\n# setup script\n${p.script}`;
  }
  return `${dns}# ${p.sitePath} (http)\n${p.httpConfig}\n\n# ${p.sitePath} (https)\n${p.tlsConfig}\n\n# setup script\n${p.script}`;
}

// Builds the preview query string from the same fields the add-domain stream
// uses, so the previewed steps match what configuring the domain will run.
function previewQuery(v: DomainFormValue): string {
  const qs = new URLSearchParams();
  qs.set("host", v.host);
  if (v.upstream) qs.set("upstream", v.upstream);
  if (v.aliases.length) qs.set("aliases", v.aliases.join(","));
  if (v.email) qs.set("email", v.email);
  if (v.staging) qs.set("staging", "1");
  if (v.replaceDns) qs.set("replaceDns", "1");
  return qs.toString();
}

// fetchDomainPreview asks the backend to render a domain's nginx config and
// setup script. No side effects. On a backend or validation error it returns
// { error } so the gate can say why the steps can't be shown yet.
//
// With a deployment it previews through that deployment's own route (open to
// anyone who can read the repo); without one, through the admin server route.
export async function fetchDomainPreview(
  v: DomainFormValue,
  serverId: string,
  signal?: AbortSignal,
  deployment?: { owner: string; repo: string; environment: string },
): Promise<DomainPreview | { error: string }> {
  const url = deployment
    ? `/api/deployments/${deploymentPath(deployment)}/domains/preview?${previewQuery(v)}`
    : `/api/servers/domains/preview?${previewQuery(v)}&server=${encodeURIComponent(serverId)}`;
  const resp = await fetch(url, {
    cache: "no-store",
    signal,
  });
  const data = (await resp.json()) as DomainPreview | { error?: string };
  if (!resp.ok) return { error: ("error" in data && data.error) || "preview failed" };
  return data as DomainPreview;
}

// deploymentPath is the encoded owner/repo/environment segment of a deployment's
// API routes.
export function deploymentPath(d: { owner: string; repo: string; environment: string }): string {
  return [d.owner, d.repo, d.environment].map(encodeURIComponent).join("/");
}

// domainAddSummary says how adding host sets it up: the proxy, and where its
// certificate comes from. A wildcard's is proved over DNS by Berth itself.
export function domainAddSummary(proxy: string | undefined, host: string): string {
  const traefik = proxy === "traefik";
  if (host.startsWith("*.")) {
    return `it ${traefik ? "routes it through Traefik" : "installs nginx if needed and writes the vhost below"}, with a Let's Encrypt wildcard certificate berth obtains over DNS.`;
  }
  return `it ${traefik ? "routes it through Traefik, which obtains" : "installs nginx if needed, writes the vhost below, and obtains"} a Let's Encrypt certificate over http.`;
}
