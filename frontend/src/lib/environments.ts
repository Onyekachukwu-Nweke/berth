// Environment names, matched the way the API matches them (keep in step with
// backend/internal/usecase/environments.go): one repo's "prod" is another's
// "production". Anything not listed matches only itself.
const ALIASES: Record<string, string> = {
  production: "production", prod: "production", prd: "production", live: "production",
  staging: "staging", stage: "staging", stg: "staging",
  development: "development", dev: "development", develop: "development",
};

export function canonicalEnvironment(env: string): string {
  const e = env.trim().toLowerCase();
  return ALIASES[e] ?? e;
}

export function sameEnvironment(a: string, b: string): boolean {
  return canonicalEnvironment(a) === canonicalEnvironment(b);
}

// The branches an environment usually deploys from, best first: production
// from main, staging from staging, development from develop. The deploy bar
// preselects the first that exists on the repo; people can still change it.
export function suggestedBranches(env: string): string[] {
  switch (canonicalEnvironment(env)) {
    case "production":
      return ["main", "master"];
    case "staging":
      return ["staging", "stage", "develop"];
    case "development":
      return ["develop", "development", "dev"];
    default:
      return [env.trim()];
  }
}
