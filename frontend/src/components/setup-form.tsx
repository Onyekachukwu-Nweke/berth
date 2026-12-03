"use client";

import { useState } from "react";
import { GithubMark } from "@/components/icons";

const input =
  "w-full rounded-md border border-line bg-bg px-2.5 py-2 text-[13px] text-cream outline-none placeholder:text-faint focus:border-line-strong";

// Collects who owns the App and who the admins are, asks the API for the
// manifest, then posts it to GitHub the way GitHub's manifest flow expects: a
// plain form submission with a "manifest" field.
export function SetupForm({ token }: { token: string }) {
  const [org, setOrg] = useState("");
  const [name, setName] = useState("Berth");
  const [admins, setAdmins] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      const resp = await fetch("/api/setup/start", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({
          token,
          org: org.trim(),
          name: name.trim(),
          admins: admins.split(",").map((a) => a.trim()).filter(Boolean),
        }),
      });
      const data = (await resp.json().catch(() => ({}))) as { action?: string; manifest?: string; error?: string };
      if (!resp.ok || !data.action || !data.manifest) {
        setError(data.error ?? `setup failed (${resp.status})`);
        setBusy(false);
        return;
      }
      const form = document.createElement("form");
      form.method = "post";
      form.action = data.action;
      const field = document.createElement("input");
      field.type = "hidden";
      field.name = "manifest";
      field.value = data.manifest;
      form.appendChild(field);
      document.body.appendChild(form);
      form.submit();
    } catch {
      setError("couldn't reach Berth");
      setBusy(false);
    }
  }

  return (
    <form onSubmit={submit} className="mt-6 space-y-4">
      {error && (
        <p role="alert" className="rounded-md border border-err/40 bg-err/10 px-3 py-2 text-[13px] text-err">
          {error}
        </p>
      )}
      <label className="block">
        <span className="text-[12px] font-medium text-cream">GitHub organization</span>
        <input className={`${input} mt-1`} placeholder="your-org" value={org} onChange={(e) => setOrg(e.target.value)} />
        <span className="mt-1 block text-[12px] leading-relaxed text-faint">
          Who owns the App, normally your company&apos;s organization (you must be one of its owners). Developers deploy
          from its repos by default. Leave empty to create it on your personal account.
        </span>
      </label>
      <label className="block">
        <span className="text-[12px] font-medium text-cream">App name</span>
        <input className={`${input} mt-1`} value={name} maxLength={34} onChange={(e) => setName(e.target.value)} />
        <span className="mt-1 block text-[12px] text-faint">Must be unique on GitHub, e.g. &ldquo;Berth Acme&rdquo;.</span>
      </label>
      <label className="block">
        <span className="text-[12px] font-medium text-cream">Admins</span>
        <input
          className={`${input} mt-1`}
          placeholder="your-github-login, another-login"
          value={admins}
          onChange={(e) => setAdmins(e.target.value)}
        />
        <span className="mt-1 block text-[12px] text-faint">GitHub logins with full control of Berth, comma-separated.</span>
      </label>
      <button
        disabled={busy || !name.trim() || !admins.trim()}
        className="flex w-full items-center justify-center gap-2 rounded-md bg-cream px-4 py-2.5 text-[13px] font-medium text-bg transition-opacity hover:opacity-90 disabled:opacity-50"
      >
        <GithubMark />
        {busy ? "Opening GitHub…" : "Create GitHub App"}
      </button>
      <p className="text-[12px] leading-relaxed text-faint">
        Next: GitHub asks you to install the App. Pick the repositories Berth may deploy, then sign in.
      </p>
    </form>
  );
}
