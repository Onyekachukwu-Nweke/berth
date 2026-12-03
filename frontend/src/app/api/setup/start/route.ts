import { backendFetch } from "@/lib/backend";
import { publicOrigin } from "@/lib/public-url";

// Starts first-run setup. The browser sends the setup token and the form; the
// origin GitHub will send people back to comes from the server, not the page.
export async function POST(request: Request) {
  let body: Record<string, unknown>;
  try {
    body = (await request.json()) as Record<string, unknown>;
  } catch {
    return Response.json({ error: "invalid request body" }, { status: 400 });
  }
  try {
    const upstream = await backendFetch("/api/setup/start", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ ...body, origin: publicOrigin(request) }),
      cache: "no-store",
    });
    return new Response(upstream.body, {
      status: upstream.status,
      headers: { "content-type": "application/json", "cache-control": "no-store" },
    });
  } catch {
    return Response.json({ error: "couldn't reach the berth backend" }, { status: 502 });
  }
}
