"use client";

import type { DnsStep } from "@/lib/domain-preview";

const tone: Record<DnsStep["action"], string> = {
  create: "text-ok",
  replace: "text-warn",
  ready: "text-ok",
  covered: "text-ok",
  manual: "text-warn",
  conflict: "text-err",
};

const label: Record<DnsStep["action"], string> = {
  create: "berth points it here",
  replace: "berth replaces it",
  ready: "already points here",
  covered: "covered by the base domain",
  manual: "point it yourself",
  conflict: "points elsewhere",
};

// DnsPlan says, for each of a domain's names, what happens to its DNS record
// when the domain is added: berth writes it in a connected zone, it is already
// right, or it has to be pointed by hand. A name pointing elsewhere blocks the
// add; an admin may choose to replace it.
export function DnsPlan({
  steps,
  ip,
  isAdmin,
  replace,
  onReplace,
}: {
  steps: DnsStep[] | null | undefined;
  ip: string;
  isAdmin: boolean;
  replace: boolean;
  onReplace: (replace: boolean) => void;
}) {
  if (!steps || steps.length === 0) {
    return (
      <p className="mt-2">
        the domain must already point at <span className="text-cream">{ip}</span>, unless it sits in a DNS zone an
        admin connected to berth.
      </p>
    );
  }
  const conflicts = steps.some((s) => s.action === "conflict");
  return (
    <div className="mt-3 space-y-1.5">
      <p className="text-[12px] text-muted">dns</p>
      <ul className="space-y-1.5">
        {steps.map((s) => (
          <li key={s.name} className="text-[12.5px] leading-5">
            <span className="text-cream">{s.name}</span>{" "}
            <span className={tone[s.action]}>· {label[s.action]}</span>
            <span className="block text-muted">{s.detail}</span>
          </li>
        ))}
      </ul>
      {isAdmin && (conflicts || replace) && (
        <label className="mt-2 flex cursor-pointer items-center gap-2 text-[12.5px] text-body">
          <input
            type="checkbox"
            checked={replace}
            onChange={(e) => onReplace(e.target.checked)}
            className="h-4 w-4 accent-lime"
          />
          replace the existing DNS record so it points at {ip}
        </label>
      )}
      {conflicts && !isAdmin && (
        <p className="text-[12.5px] text-err">berth won&apos;t add this domain while a name points elsewhere.</p>
      )}
    </div>
  );
}
