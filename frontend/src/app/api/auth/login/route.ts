import { NextResponse } from "next/server";
import { authConfig } from "@/lib/auth-config";
import { publicOrigin } from "@/lib/public-url";
import { OAUTH_STATE_COOKIE } from "@/lib/session-cookie";

// Starts GitHub sign-in through the berth GitHub App. A GitHub App asks for
// no scopes: what it can touch is set by the App's permissions and where it is
// installed, and what a person can touch is their own access on GitHub.
export async function GET(request: Request) {
  const origin = publicOrigin(request);
  const config = await authConfig();
  if (!config) {
    return NextResponse.redirect(`${origin}/login?error=backend`);
  }
  if (!config.configured) {
    return NextResponse.redirect(`${origin}/setup`);
  }
  const clientId = config.clientId;
  const next = new URL(request.url).searchParams.get("next") ?? "/";
  const state = crypto.randomUUID();
  const url = new URL("https://github.com/login/oauth/authorize");
  url.searchParams.set("client_id", clientId);
  url.searchParams.set("redirect_uri", `${origin}/api/auth/callback`);
  url.searchParams.set("state", state);
  url.searchParams.set("allow_signup", "false");

  const res = NextResponse.redirect(url.toString());
  res.cookies.set(OAUTH_STATE_COOKIE, JSON.stringify({ state, next: safeNext(next) }), {
    httpOnly: true,
    sameSite: "lax",
    secure: origin.startsWith("https://"),
    path: "/",
    maxAge: 600,
  });
  return res;
}

// Only same-site paths are honored after sign-in (no open redirect).
function safeNext(next: string): string {
  return next.startsWith("/") && !next.startsWith("//") ? next : "/";
}
