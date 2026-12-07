import { useEffect } from "react";
import { useLocation, useNavigate } from "react-router-dom";

import { isApplePlatform } from "../shell/paletteCommands";

export type SettingsSectionId =
  | "general"
  | "models"
  | "mcp"
  | "projects"
  | "agents"
  | "routines"
  | "appearance"
  | "updates"
  | "account"
  | "advanced";

const SETTINGS_SECTION_IDS = new Set<string>([
  "general",
  "models",
  "mcp",
  "projects",
  "agents",
  "routines",
  "appearance",
  "updates",
  "account",
  "advanced",
]);

export function isSettingsSection(value: string | null): value is SettingsSectionId {
  return value !== null && SETTINGS_SECTION_IDS.has(value);
}

export function settingsShortcutKeys() {
  return isApplePlatform() ? ["⌘", ","] : ["Ctrl", ","];
}

export function openSettingsSearch(search: string, section: SettingsSectionId) {
  const params = new URLSearchParams(search);
  params.set("settings", section);
  return `?${params.toString()}`;
}

export function closeSettingsSearch(search: string) {
  const params = new URLSearchParams(search);
  params.delete("settings");
  const next = params.toString();
  return next ? `?${next}` : "";
}

export function useSettingsSection(): SettingsSectionId | null {
  const { search } = useLocation();
  const value = new URLSearchParams(search).get("settings");
  if (!value) return null;
  return isSettingsSection(value) ? value : "general";
}

export function SettingsRedirect({ section }: { section: SettingsSectionId }) {
  const location = useLocation();
  const navigate = useNavigate();
  useEffect(() => {
    const params = new URLSearchParams(location.search);
    params.set("settings", section);
    navigate({ pathname: "/ui/", search: `?${params.toString()}`, hash: location.hash }, { replace: true });
  }, [location.hash, location.search, navigate, section]);
  return null;
}
