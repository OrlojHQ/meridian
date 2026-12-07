import type { Capsule } from "../api/generated/types.gen";

function clock(value: string | undefined): string {
  if (!value) return "";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "";
  return date.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
}

// Shown while Meridian cannot refresh the GitHub App token in a Capsule
// (ADR 0061), so gh and git push do not fail without explanation.
export function CapsuleGitHubAccessNotice({ capsule }: { capsule: Capsule }) {
  const access = capsule.githubAccess;
  if (!access) return null;
  if (access.state === "expired") {
    return (
      <p className="warning" role="alert">
        GitHub access expired in this Capsule. <code>gh</code> and <code>git push</code> to
        GitHub fail until Meridian mints a new token. Meridian keeps trying; starting a new
        session also delivers a fresh token.
      </p>
    );
  }
  const expires = clock(access.expiresAt);
  return (
    <p className="notice" role="status">
      Meridian could not refresh this Capsule&rsquo;s GitHub token and is retrying.
      {expires ? ` The current token works until ${expires}.` : ""}
    </p>
  );
}
