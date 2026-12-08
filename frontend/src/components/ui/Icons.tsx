import type { ReactNode, SVGProps } from "react";

type IconProps = SVGProps<SVGSVGElement>;

function Icon({
  children,
  ...props
}: IconProps & { children: ReactNode }) {
  return (
    <svg
      aria-hidden="true"
      viewBox="0 0 20 20"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.6"
      strokeLinecap="round"
      strokeLinejoin="round"
      {...props}
    >
      {children}
    </svg>
  );
}

export function PlusIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M10 4v12M4 10h12" />
    </Icon>
  );
}

export function MenuIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M4 6h12M4 10h12M4 14h12" />
    </Icon>
  );
}

export function CloseIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="m5 5 10 10M15 5 5 15" />
    </Icon>
  );
}

export function ActivityIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M3 10h3l2-5 4 10 2-5h3" />
    </Icon>
  );
}

export function ScreenIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <rect x="2.5" y="3.5" width="15" height="10.5" rx="1.5" />
      <path d="M7 16.5h6M10 14v2.5" />
    </Icon>
  );
}

export function QueueIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M8.5 5.5H16M8.5 10H16M8.5 14.5H16" />
      <path d="m3.5 5.5 1.2 1.2 2-2.2M4 10h1.5M4 14.5h1.5" />
    </Icon>
  );
}

export function PullRequestIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <circle cx="5.5" cy="5.5" r="2" />
      <circle cx="5.5" cy="14.5" r="2" />
      <circle cx="14.5" cy="14.5" r="2" />
      <path d="M5.5 7.5v5M14.5 12.5V8a2.5 2.5 0 0 0-2.5-2.5H10" />
      <path d="m11.5 3.75-1.75 1.75 1.75 1.75" />
    </Icon>
  );
}

export function BoardIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <rect x="3" y="4" width="4" height="12" rx="1" />
      <rect x="8.5" y="4" width="4" height="8" rx="1" />
      <rect x="14" y="4" width="3" height="5" rx="1" />
    </Icon>
  );
}

export function ThreadIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M4 5.5A2.5 2.5 0 0 1 6.5 3h7A2.5 2.5 0 0 1 16 5.5v5a2.5 2.5 0 0 1-2.5 2.5H9l-4 3v-3.5A2.5 2.5 0 0 1 4 10.5z" />
    </Icon>
  );
}

export function SearchIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <circle cx="8.5" cy="8.5" r="4.5" />
      <path d="m12 12 4 4" />
    </Icon>
  );
}

export function ChevronIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="m7 5 5 5-5 5" />
    </Icon>
  );
}

export function ChangesIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <circle cx="5" cy="5" r="1.5" />
      <circle cx="15" cy="15" r="1.5" />
      <path d="M5 6.5V12a3 3 0 0 0 3 3h5.5M15 13.5V8a3 3 0 0 0-3-3H6.5" />
    </Icon>
  );
}

export function FilesIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M3.5 6.5h5l1.5 2h6.5v7.5h-13zM3.5 6.5V4h5l1.5 2" />
    </Icon>
  );
}

export function TerminalIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M4 6.5 8.5 10.5 4 14.5" />
      <path d="M10.5 14.5H16" />
    </Icon>
  );
}

export function PreviewIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M2.5 10s2.5-4.5 7.5-4.5 7.5 4.5 7.5 4.5-2.5 4.5-7.5 4.5S2.5 10 2.5 10Z" />
      <circle cx="10" cy="10" r="2" />
    </Icon>
  );
}

export function MoreIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <circle cx="4" cy="10" r=".8" fill="currentColor" />
      <circle cx="10" cy="10" r=".8" fill="currentColor" />
      <circle cx="16" cy="10" r=".8" fill="currentColor" />
    </Icon>
  );
}

export function WarningIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M10 3 2.5 16.5h15L10 3Z" />
      <path d="M10 8.5v3.5M10 14.5v.01" />
    </Icon>
  );
}

export function CommandIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M7.5 7.5h5v5h-5zM7.5 7.5V5.75a1.75 1.75 0 1 0-1.75 1.75zM12.5 7.5h1.75a1.75 1.75 0 1 0-1.75-1.75zM12.5 12.5v1.75a1.75 1.75 0 1 0 1.75-1.75zM7.5 12.5H5.75a1.75 1.75 0 1 0 1.75 1.75z" />
    </Icon>
  );
}

export function ThemeIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <circle cx="10" cy="10" r="3.25" />
      <path d="M10 2.75v1.5M10 15.75v1.5M2.75 10h1.5M15.75 10h1.5M4.7 4.7l1.05 1.05M14.25 14.25l1.05 1.05M15.3 4.7l-1.05 1.05M5.75 14.25l-1.05 1.05" />
    </Icon>
  );
}

export function SettingsIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M4 5.5h5M13 5.5h3M4 10h2M10 10h6M4 14.5h7M15 14.5h1" />
      <circle cx="11" cy="5.5" r="1.75" />
      <circle cx="8" cy="10" r="1.75" />
      <circle cx="13" cy="14.5" r="1.75" />
    </Icon>
  );
}

// Settings gear. The path is Lucide's settings icon, scaled from its 24 view
// box into this file's 20 view box. The slider mark above stays on Harness
// settings.
//
// Copyright (c) 2026 Lucide Icons and Contributors
// Permission to use, copy, modify, and/or distribute this icon for any purpose
// with or without fee is hereby granted, provided that the above copyright
// notice and this permission notice appear in all copies.
export function GearIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M8.059 3.447a1.95 1.95 0 0 1 3.883 0 1.95 1.95 0 0 0 2.766 1.596 1.95 1.95 0 0 1 1.942 3.361 1.95 1.95 0 0 0 0 3.193 1.95 1.95 0 0 1-1.942 3.361 1.95 1.95 0 0 0-2.766 1.596 1.95 1.95 0 0 1-3.882 0 1.95 1.95 0 0 0-2.767-1.596 1.95 1.95 0 0 1-1.942-3.361 1.95 1.95 0 0 0 0-3.192A1.95 1.95 0 0 1 5.292 5.043a1.95 1.95 0 0 0 2.766-1.596" />
      <circle cx="10" cy="10" r="2.5" />
    </Icon>
  );
}

// A routine: a clock that comes back around.
export function RoutineIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M16.2 8.6A6.4 6.4 0 1 0 15 13.4" />
      <path d="M16.5 4.8v3.9h-3.9" />
      <path d="M10 6.8V10l2.1 1.4" />
    </Icon>
  );
}

// The signed-in person: Account settings.
export function AccountIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <circle cx="10" cy="7" r="3" />
      <path d="M4.5 16.5c.8-2.9 2.9-4.5 5.5-4.5s4.7 1.6 5.5 4.5" />
    </Icon>
  );
}

// The daemon the window talks to: bundled on this computer or one the
// operator chose.
export function GatewayIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <rect x="3.5" y="3.5" width="13" height="5" rx="1.5" />
      <rect x="3.5" y="11.5" width="13" height="5" rx="1.5" />
      <path d="M6.5 6h.01M6.5 14h.01" />
    </Icon>
  );
}

export function ToolIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M12.5 3.5a3.5 3.5 0 0 0-3.3 4.7L3.8 13.6a1.4 1.4 0 0 0 2 2l5.4-5.4a3.5 3.5 0 0 0 4.7-3.3l-2 2-2-.6-.6-2z" />
    </Icon>
  );
}

export function FileIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M5 2.5h6.5L15 6v11.5H5z" />
      <path d="M11.5 2.5V6H15M7.5 10h5M7.5 13h5" />
    </Icon>
  );
}

export function UpdateIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M10 4.5v7.5M6.75 8.75 10 12l3.25-3.25M5 15.5h10" />
    </Icon>
  );
}

export function CheckIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="m4.5 10.5 3.5 3.5 7.5-8" />
    </Icon>
  );
}

export function SendIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M10 16V4M5 9l5-5 5 5" />
    </Icon>
  );
}

export function StopIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <rect x="5.5" y="5.5" width="9" height="9" rx="1.5" fill="currentColor" />
    </Icon>
  );
}

export function TrashIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M4 6h12M8 6V4.5h4V6M6 6l.7 9.5h6.6L14 6M8.5 9v4M11.5 9v4" />
    </Icon>
  );
}

export function PinIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M7.5 3.5h5l-.8 4.5 2.8 3H5.5l2.8-3-.8-4.5zM10 11v5.5" />
    </Icon>
  );
}

export function ThoughtIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M10 3.5 11.5 8.5 16.5 10l-5 1.5L10 16.5l-1.5-5L3.5 10l5-1.5z" />
    </Icon>
  );
}

export function CopyIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <rect x="7.5" y="7.5" width="8.5" height="8.5" rx="1.5" />
      <path d="M5.5 12.5H5a1.5 1.5 0 0 1-1.5-1.5V5A1.5 1.5 0 0 1 5 3.5h6A1.5 1.5 0 0 1 12.5 5v.5" />
    </Icon>
  );
}

export function WrapIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M4 5.5v9M16 5.5v9M7 10h6M10.75 7.75 13 10l-2.25 2.25" />
    </Icon>
  );
}

export function ArrowDownIcon(props: IconProps) {
  return (
    <Icon {...props}>
      <path d="M10 4.5v11M5.5 11.25 10 15.75l4.5-4.5" />
    </Icon>
  );
}
