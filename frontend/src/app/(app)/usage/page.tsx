import { Page } from "@/components/page-header";
import { UsageSummaryView } from "@/components/usage-summary";
import { getCurrentUser } from "@/lib/session";

export const metadata = { title: "Usage" };

// Usage: each deployment's CPU-hours and GB-hours over a month. People see the
// deployments of repos they can reach; admins also see removed deployments.
export default async function UsagePage() {
  const user = await getCurrentUser();
  return (
    <Page>
      <UsageSummaryView isAdmin={Boolean(user?.isAdmin)} />
    </Page>
  );
}
