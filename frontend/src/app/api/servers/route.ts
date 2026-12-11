import { NextResponse } from "next/server";
import { backendFetch, backendURL } from "@/lib/backend";

export const dynamic = "force-dynamic";

// Lists the servers the person may see, for views that reload the list after a
// change the backend shapes itself (a base domain adds deployment addresses).
export async function GET() {
  let resp: Response;
  try {
    resp = await backendFetch(`${backendURL()}/api/servers`, { cache: "no-store" });
  } catch {
    return NextResponse.json({ error: "couldn't reach the berth backend" }, { status: 502 });
  }
  return new NextResponse(await resp.text(), {
    status: resp.status,
    headers: { "content-type": "application/json", "cache-control": "no-store" },
  });
}

// Proxies "add server" to the Go backend, which SSHes in with the root password,
// probes the specs, and stores the server. The root password only transits the
// local backend; it is never persisted by the frontend.
export async function POST(request: Request) {
  let resp: Response;
  try {
    resp = await backendFetch(`${backendURL()}/api/servers`, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: await request.text(),
    });
  } catch {
    return NextResponse.json({ error: "couldn't reach the berth backend" }, { status: 502 });
  }
  const body = await resp.text();
  return new NextResponse(body, {
    status: resp.status,
    headers: { "content-type": "application/json" },
  });
}
