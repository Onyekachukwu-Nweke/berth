"use client";

import { useState } from "react";
import { ChevronDown } from "@/components/icons";
import { formatDay } from "@/lib/dates";
import type { ServerView } from "@/lib/servers";

export type BaseDomainFormValue = { name: string; email: string; staging: boolean };

// Mirrors the backend's hostname check so the button only lights up for a name
// it accepts.
const FQDN = /^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$/;

// BaseDomainPanel shows the server's base domain, or offers to set one. With a
// base domain, Berth points *.<name> at the server in a connected DNS zone,
// obtains one wildcard certificate, and serves every deployment on the server
// at https://<repo>-<environment>.<name> as soon as it is deployed.
export function BaseDomainPanel({
  server,
  onSet,
  onRemove,
}: {
  server: ServerView;
  onSet: (value: BaseDomainFormValue) => void;
  onRemove: () => void;
}) {
  const base = server.baseDomain;
  const [name, setName] = useState("");
  const [email, setEmail] = useState("");
  const [staging, setStaging] = useState(false);
  const [showAdvanced, setShowAdvanced] = useState(false);

  const clean = name
    .trim()
    .toLowerCase()
    .replace(/^https?:\/\//, "")
    .replace(/^\*\./, "")
    .replace(/[/.]+$/, "");
  const valid = FQDN.test(clean);

  if (base) {
    const addresses = (server.domains ?? []).filter((d) => d.base).length;
    return (
      <div className="flex flex-col gap-3 border-t border-line px-4 py-4 sm:flex-row sm:items-center sm:justify-between">
        <div className="min-w-0">
          <p className="text-[13px] font-medium text-cream">Base domain</p>
          <p className="mt-1 text-[13px] text-body">
            <span className="text-cream">*.{base.name}</span>
            <span className="text-faint"> · </span>
            {addresses} deployment address{addresses === 1 ? "" : "es"}
            <span className="text-faint"> · </span>
            certificate valid until {formatDay(base.certExpires)}, renewed automatically
            {base.staging && <span className="ml-2 rounded border border-warn/40 px-1.5 text-[11px] text-warn">staging</span>}
          </p>
          <p className="mt-1 text-[12px] text-muted">
            each deployment here is served at <span className="text-cream">https://&lt;repo&gt;-&lt;environment&gt;.{base.name}</span>
          </p>
        </div>
        <button
          onClick={onRemove}
          className="shrink-0 self-start rounded-md border border-line px-3 py-1.5 text-[12px] text-muted transition-colors hover:border-err/50 hover:text-err sm:self-center"
        >
          remove
        </button>
      </div>
    );
  }

  function submit() {
    if (!valid) return;
    onSet({ name: clean, email: email.trim(), staging });
  }

  return (
    <div className="border-t border-line px-4 py-4">
      <p className="text-[13px] font-medium text-cream">Base domain</p>
      <p className="mt-1 text-[12px] leading-5 text-muted">
        give every deployment on this server its own https address with no DNS work: berth points{" "}
        <span className="text-cream">*.{clean || "apps.example.com"}</span>
        {` at ${server.ip} and gets one wildcard certificate. the domain must sit in a DNS zone connected under `}
        <span className="text-cream">Access → DNS zones</span>.
      </p>
      <div className="mt-3 flex flex-col gap-2 sm:flex-row">
        <input
          value={name}
          onChange={(e) => setName(e.target.value)}
          onKeyDown={(e) => e.key === "Enter" && submit()}
          placeholder={`${server.name.toLowerCase().replace(/[^a-z0-9]+/g, "-")}.apps.example.com`}
          className={`min-w-0 flex-1 rounded-md border bg-surface px-3 py-2 text-[13px] text-cream placeholder:text-muted focus:outline-none ${
            !name || valid ? "border-line focus:border-line-strong" : "border-err/40"
          }`}
        />
        <button
          onClick={submit}
          disabled={!valid}
          className="rounded-md border border-line-strong bg-surface-hover px-4 py-2 text-[12.5px] font-medium text-cream transition-colors disabled:cursor-not-allowed disabled:opacity-40"
        >
          {valid ? `use *.${clean}` : "set base domain"}
        </button>
      </div>
      <button
        onClick={() => setShowAdvanced((v) => !v)}
        aria-expanded={showAdvanced}
        className="mt-3 flex items-center gap-1.5 text-[12px] text-muted transition-colors hover:text-cream"
      >
        <ChevronDown className={`text-faint transition-transform ${showAdvanced ? "" : "-rotate-90"}`} />
        advanced
      </button>
      {showAdvanced && (
        <div className="mt-3 space-y-3">
          <label className="block">
            <span className="mb-1.5 block text-[12px] text-muted">contact email (Let&apos;s Encrypt account, optional)</span>
            <input
              value={email}
              onChange={(e) => setEmail(e.target.value)}
              placeholder="you@example.com"
              className="w-full rounded-md border border-line bg-surface px-3 py-2 text-[13px] text-cream placeholder:text-muted focus:border-line-strong focus:outline-none"
            />
          </label>
          <label className="flex cursor-pointer items-center gap-2 text-[13px] text-body">
            <input
              type="checkbox"
              checked={staging}
              onChange={(e) => setStaging(e.target.checked)}
              className="h-4 w-4 accent-lime"
            />
            use Let&apos;s Encrypt staging (untrusted certificate, for trying the setup out)
          </label>
        </div>
      )}
    </div>
  );
}
