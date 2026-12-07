import type { ProviderConnectionType } from "../../api/generated/types.gen";
// Official Claude mark, unchanged, from https://claude.com/icon.svg. It
// identifies Claude connections only; Anthropic's own mark is not used.
import claudeMark from "../../assets/claude-mark.svg";
// Google's Antigravity mark from https://antigravity.google/favicon.svg,
// without the favicon's background disc. It identifies Antigravity sign-ins
// only.
import antigravityMark from "../../assets/antigravity-mark.svg";
import { harnessLogos } from "./HarnessMark";

// Official Cursor mark (cube geometry, centered in a square viewBox) used only
// to identify standalone Cursor provider connections.
const cursorLogo = {
  viewBox: "-33 0 532.73 532.09",
  path: "M457.43,125.94L244.42,2.96c-6.84-3.95-15.28-3.95-22.12,0L9.3,125.94c-5.75,3.32-9.3,9.46-9.3,16.11v247.99c0,6.65,3.55,12.79,9.3,16.11l213.01,122.98c6.84,3.95,15.28,3.95,22.12,0l213.01-122.98c5.75-3.32,9.3-9.46,9.3-16.11v-247.99c0-6.65-3.55-12.79-9.3-16.11h-.01ZM444.05,151.99l-205.63,356.16c-1.39,2.4-5.06,1.42-5.06-1.36v-233.21c0-4.66-2.49-8.97-6.53-11.31L24.87,145.67c-2.4-1.39-1.42-5.06,1.36-5.06h411.26c5.84,0,9.49,6.33,6.57,11.39h-.01Z",
};

// ProviderMark identifies the service behind a provider connection. Claude
// connections use Claude's mark. OpenAI and ChatGPT connections use OpenAI's
// Blossom under the same terms as the Codex harness mark (black or white
// only, with its clear space). Self-hosted endpoints are not a brand, so they
// get a neutral server glyph.
export function ProviderMark({
  provider,
  size = "md",
}: {
  provider: ProviderConnectionType;
  size?: "sm" | "md";
}) {
  const className = `provider-mark provider-mark-${size}`;
  if (provider === "anthropic") {
    return (
      <span className={`${className} provider-mark-claude`} aria-hidden="true">
        <img src={claudeMark} alt="" />
      </span>
    );
  }
  if (provider === "openai" || provider === "chatgpt") {
    const blossom = harnessLogos.codex;
    return (
      <span className={`${className} provider-mark-openai`} aria-hidden="true">
        <svg viewBox={blossom.viewBox} focusable="false">
          <path d={blossom.path} fill="currentColor" />
        </svg>
      </span>
    );
  }
  if (provider === "grok" || provider === "xai") {
    const grok = harnessLogos.grok;
    return (
      <span className={`${className} provider-mark-grok`} aria-hidden="true">
        <svg viewBox={grok.viewBox} focusable="false">
          <path d={grok.path} fill="currentColor" />
        </svg>
      </span>
    );
  }
  if (provider === "cursor") {
    return (
      <span className={`${className} provider-mark-cursor`} aria-hidden="true">
        <svg viewBox={cursorLogo.viewBox} focusable="false">
          <path d={cursorLogo.path} fill="currentColor" />
        </svg>
      </span>
    );
  }
  if (provider === "antigravity") {
    return (
      <span className={`${className} provider-mark-antigravity`} aria-hidden="true">
        <img src={antigravityMark} alt="" />
      </span>
    );
  }
  return (
    <span className={`${className} provider-mark-endpoint`} aria-hidden="true">
      <svg
        viewBox="0 0 20 20"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinecap="round"
        strokeLinejoin="round"
        focusable="false"
      >
        <rect x="3.5" y="3.5" width="13" height="5" rx="1.25" />
        <rect x="3.5" y="11.5" width="13" height="5" rx="1.25" />
        <path d="M6.5 6h.01M6.5 14h.01M10 6h3.5M10 14h3.5" />
      </svg>
    </span>
  );
}
