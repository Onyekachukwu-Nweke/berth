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
};

// formatDomainPreview lays the artifacts out as one reviewable block: the
// config files with their paths, then the script.
export function formatDomainPreview(p: DomainPreview): string {
  if (p.proxy === "traefik") {
    return `# ${p.sitePath} (route)\n${p.httpConfig}\n# ${p.staticPath} (traefik static config)\n${p.tlsConfig}\n# setup script\n${p.script}`;
  }
  return `# ${p.sitePath} (http)\n${p.httpConfig}\n\n# ${p.sitePath} (https)\n${p.tlsConfig}\n\n# setup script\n${p.script}`;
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
