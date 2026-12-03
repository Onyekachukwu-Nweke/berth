import { backendFetch } from "@/lib/backend";

export type AuthConfig = { clientId: string; appSlug: string; installUrl: string; configured: boolean };

// The API's public sign-in settings. The GitHub App can be set up after the
// API starts (first-run setup), so this is read per request, never baked in.
// Null when the API can't be reached.
export async function authConfig(): Promise<AuthConfig | null> {
  try {
    const resp = await backendFetch("/api/auth/config", { cache: "no-store" });
    return resp.ok ? ((await resp.json()) as AuthConfig) : null;
  } catch {
    return null;
  }
}
