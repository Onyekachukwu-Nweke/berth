import { NextResponse } from "next/server";
import { backendFetch } from "@/lib/backend";
import { publicOrigin } from "@/lib/public-url";

// GitHub sends the browser here after "Create GitHub App" with a one-time code.
// The API trades it for the App's credentials, then the person installs the
// App on their account; GitHub brings them to the sign-in page after that.
export async function GET(request: Request) {
  const origin = publicOrigin(request);
  const url = new URL(request.url);
  const code = url.searchParams.get("code");
  const state = url.searchParams.get("state");
  const fail = (reason: string) => NextResponse.redirect(`${origin}/setup?error=${encodeURIComponent(reason)}`);
  if (!code || !state) return fail("GitHub didn't send the App back. Start setup again.");

  let resp: Response;
  try {
    resp = await backendFetch("/api/setup/complete", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ code, state }),
      cache: "no-store",
    });
  } catch {
    return fail("Couldn't reach the Berth API. Try again in a moment.");
  }
  const data = (await resp.json().catch(() => ({}))) as { installUrl?: string; error?: string };
  if (resp.status === 409) return NextResponse.redirect(`${origin}/login`);
  if (!resp.ok || !data.installUrl?.startsWith("https://github.com/apps/")) {
    return fail(data.error ?? "Couldn't finish registering the GitHub App. Start setup again.");
  }
  return NextResponse.redirect(data.installUrl);
}
