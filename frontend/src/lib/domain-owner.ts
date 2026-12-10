import type { Domain } from "@/lib/servers";

// domainBelongsTo mirrors the backend rule: a tagged domain is its deployment's
// only; an untagged one belongs to whichever deployment records its port.
export function domainBelongsTo(d: Domain, dep: { deploymentId: string; port: number }): boolean {
  if (d.deployment) return d.deployment === dep.deploymentId;
  return dep.port > 0 && d.upstream === String(dep.port);
}
