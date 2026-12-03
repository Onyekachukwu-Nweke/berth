import { redirect } from "next/navigation";
import { LogoMark } from "@/components/icons";
import { SetupForm } from "@/components/setup-form";
import { authConfig } from "@/lib/auth-config";

export const metadata = { title: "Set up" };

// First-run setup: register Berth's GitHub App from a manifest. Reachable
// without a session, so the API checks the setup token and refuses once set up.
export default async function SetupPage({
  searchParams,
}: {
  searchParams: Promise<{ token?: string; error?: string }>;
}) {
  const { token, error } = await searchParams;
  const config = await authConfig();
  if (config?.configured) redirect("/login");

  return (
    <main className="flex min-h-screen flex-col items-center justify-center px-4 py-10">
      <div className="w-full max-w-[440px]">
        <div className="mb-8 flex items-center gap-2 text-cream">
          <LogoMark className="text-lime" width={26} height={26} />
          <span className="text-[17px] font-semibold tracking-tight">Berth</span>
        </div>
        <h1 className="text-[22px] font-semibold tracking-tight text-cream">Set up Berth</h1>
        <p className="mt-1.5 text-[13px] leading-relaxed text-muted">
          Berth signs people in and works with repositories through its own GitHub App. Create it in one step: GitHub
          shows you the App with everything filled in, you click Create, and you come straight back.
        </p>
        {!config && (
          <p role="alert" className="mt-5 rounded-md border border-err/40 bg-err/10 px-3 py-2 text-[13px] text-err">
            Couldn&apos;t reach the Berth API. Check that it&apos;s running, then reload.
          </p>
        )}
        {error && (
          <p role="alert" className="mt-5 rounded-md border border-err/40 bg-err/10 px-3 py-2 text-[13px] text-err">
            {`${error} Open the setup link from the installer again to retry.`}
          </p>
        )}
        {token ? (
          <SetupForm token={token} />
        ) : (
          <p className="mt-6 rounded-md border border-line bg-surface px-3 py-2.5 text-[13px] leading-relaxed text-muted">
            Open the setup link the installer printed. It ends in <span className="text-cream">?token=…</span>, which
            proves you&apos;re the one who installed Berth. Lost it? It&apos;s <span className="text-cream">BERTH_SETUP_TOKEN</span>{" "}
            in <span className="text-cream">/opt/berth/.env</span>.
          </p>
        )}
      </div>
    </main>
  );
}
