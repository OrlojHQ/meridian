import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { api } from "../api/client";
import type { Capsule } from "../api/generated/types.gen";
import { ProjectScreenSettings } from "./ProjectScreenSettings";
import { ProofOfWorkGallery } from "./ProofOfWorkGallery";
import { ScreenView, screenSocketURL } from "./ScreenView";

vi.mock("@novnc/novnc", () => {
  class FakeRFB extends EventTarget {
    viewOnly = true;
    scaleViewport = true;
    resizeSession = false;
    clipViewport = false;
    background = "";
    focusOnClick = false;
    constructor(_target: HTMLElement, _url: string) {
      super();
      queueMicrotask(() => {
        this.dispatchEvent(new Event("connect"));
      });
    }
    disconnect() {
      // noop
    }
  }
  return { default: FakeRFB };
});

function withQueryClient(ui: React.ReactElement) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(<QueryClientProvider client={qc}>{ui}</QueryClientProvider>);
}

const readyCapsule: Capsule = {
  id: "cap_screen_1",
  projectId: "prj_1",
  timelineId: "tml_1",
  restoreComplete: true,
  name: "web-app",
  state: "Ready",
  desiredState: "Ready",
  createdAt: "2026-06-01T12:00:00Z",
  updatedAt: "2026-06-01T12:00:00Z",
  resourceVersion: 1,
};

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("ScreenView", () => {
  it("renders asleep state with Start Screen and preview port launchers", async () => {
    vi.spyOn(api, "capsuleScreen").mockResolvedValue({
      capsuleId: readyCapsule.id,
      state: "sleeping",
      activeViewers: 0,
      hasController: false,
      agentDriving: false,
      recording: false,
    });
    vi.spyOn(api, "previewPorts").mockResolvedValue({ items: [{ port: 3000 }] });
    vi.spyOn(api, "capsuleMedia").mockResolvedValue({ items: [] });
    const startSpy = vi.spyOn(api, "startCapsuleScreen").mockResolvedValue({
      capsuleId: readyCapsule.id,
      state: "active",
      currentUrl: "http://127.0.0.1:3000",
      activeViewers: 0,
      hasController: false,
      agentDriving: false,
      recording: false,
    });
    vi.spyOn(api, "screenTicket").mockResolvedValue({
      ticket: "tok123",
      expiresAt: "2026-06-01T12:01:00Z",
      webSocketPath: "/capsules/cap_screen_1/screen/attach",
    });

    withQueryClient(<ScreenView capsule={readyCapsule} supported />);

    await screen.findByRole("button", { name: "Start Screen" });
    const openPort = await screen.findByRole("button", { name: "Open :3000" });
    fireEvent.click(openPort);

    await waitFor(() => {
      expect(startSpy).toHaveBeenCalledWith(readyCapsule.id, "http://127.0.0.1:3000");
    });
  });

  it("switches between Watch and Take Over and triggers Screenshot", async () => {
    vi.spyOn(api, "capsuleScreen").mockResolvedValue({
      capsuleId: readyCapsule.id,
      state: "active",
      currentUrl: "http://127.0.0.1:3000/dashboard",
      activeViewers: 1,
      hasController: false,
      agentDriving: true,
      recording: false,
    });
    vi.spyOn(api, "previewPorts").mockResolvedValue({ items: [{ port: 3000 }] });
    vi.spyOn(api, "capsuleMedia").mockResolvedValue({ items: [] });
    const ticketSpy = vi.spyOn(api, "screenTicket").mockResolvedValue({
      ticket: "tok456",
      expiresAt: "2026-06-01T12:01:00Z",
      webSocketPath: "/capsules/cap_screen_1/screen/attach",
    });
    const shotSpy = vi.spyOn(api, "captureCapsuleScreenshot").mockResolvedValue({
      id: "med_1",
      capsuleId: readyCapsule.id,
      kind: "screenshot",
      mediaType: "image/png",
      sizeBytes: 1024,
      createdBy: "operator",
      createdAt: "2026-06-01T12:00:05Z",
      contentUrl: "/capsules/cap_screen_1/media/med_1",
    });

    withQueryClient(<ScreenView capsule={readyCapsule} supported />);

    await screen.findByText("Agent browsing…");
    expect(ticketSpy).toHaveBeenCalledWith(readyCapsule.id, "view", false, expect.any(AbortSignal));

    fireEvent.click(screen.getByRole("button", { name: "Take Over" }));
    await waitFor(() => {
      expect(ticketSpy).toHaveBeenCalledWith(readyCapsule.id, "control", false, expect.any(AbortSignal));
    });

    fireEvent.click(screen.getByRole("button", { name: "Screenshot" }));
    await waitFor(() => {
      expect(shotSpy).toHaveBeenCalledWith(readyCapsule.id);
    });
  });
});

describe("screenSocketURL", () => {
  it("accepts only this Capsule's same-origin attach path", () => {
    const ticket = { ticket: "tok", expiresAt: "2026-06-01T12:01:00Z" };
    const url = new URL(
      screenSocketURL({ ...ticket, webSocketPath: "/capsules/cap_screen_1/screen/attach" }, "cap_screen_1"),
    );
    expect(url.protocol).toMatch(/^wss?:$/);
    expect(url.pathname).toBe("/capsules/cap_screen_1/screen/attach");
    expect(url.searchParams.get("ticket")).toBe("tok");

    for (const webSocketPath of [
      "//evil.example/capsules/cap_screen_1/screen/attach",
      "https://evil.example/capsules/cap_screen_1/screen/attach",
      "/capsules/cap_other/screen/attach",
      "/capsules/cap_screen_1/shell/attach",
      "/capsules/cap_screen_1/screen/attach?ticket=fixed",
    ]) {
      expect(() => screenSocketURL({ ...ticket, webSocketPath }, "cap_screen_1")).toThrow();
    }
  });
});

describe("ScreenView takeover", () => {
  it("keeps a forced takeover connected instead of reconnecting after connect", async () => {
    vi.spyOn(api, "capsuleScreen").mockResolvedValue({
      capsuleId: readyCapsule.id,
      state: "active",
      activeViewers: 0,
      hasController: true,
      agentDriving: false,
      recording: false,
    });
    vi.spyOn(api, "previewPorts").mockResolvedValue({ items: [] });
    vi.spyOn(api, "capsuleMedia").mockResolvedValue({ items: [] });
    const okTicket = {
      ticket: "tok789",
      expiresAt: "2026-06-01T12:01:00Z",
      webSocketPath: "/capsules/cap_screen_1/screen/attach",
    };
    const ticketSpy = vi
      .spyOn(api, "screenTicket")
      .mockResolvedValueOnce(okTicket) // initial Watch
      .mockRejectedValueOnce({ error: { code: "conflict", message: "another viewer controls this screen" } })
      .mockResolvedValue(okTicket);

    withQueryClient(<ScreenView capsule={readyCapsule} supported />);
    fireEvent.click(await screen.findByRole("button", { name: "Take Over" }));
    fireEvent.click(await screen.findByRole("button", { name: "Force Take Over" }));

    await waitFor(() => {
      expect(ticketSpy).toHaveBeenCalledWith(readyCapsule.id, "control", true, expect.any(AbortSignal));
    });
    await screen.findByText("In control");
    const calls = ticketSpy.mock.calls.length;
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(ticketSpy.mock.calls.length).toBe(calls);
  });
});

describe("ProofOfWorkGallery", () => {
  it("drops items whose content URL is not this Station's media endpoint and strips hostile text", async () => {
    vi.spyOn(api, "capsuleMedia").mockResolvedValue({
      items: [
        {
          id: "med_ok",
          capsuleId: readyCapsule.id,
          kind: "screenshot",
          mediaType: "image/png",
          caption: "Safe‮ caption",
          sizeBytes: 10,
          createdBy: "agent",
          createdAt: "2026-06-01T12:00:00Z",
          contentUrl: "/capsules/cap_screen_1/media/med_ok",
        },
        {
          id: "med_evil",
          capsuleId: readyCapsule.id,
          kind: "screenshot",
          mediaType: "image/png",
          caption: "Evil",
          sizeBytes: 10,
          createdBy: "agent",
          createdAt: "2026-06-01T12:00:00Z",
          contentUrl: "https://evil.example/track.png",
        },
      ],
    });

    withQueryClient(<ProofOfWorkGallery capsuleId={readyCapsule.id} />);

    await screen.findByText("Safe caption");
    expect(screen.queryByText("Evil")).toBeNull();
    for (const img of screen.getAllByRole("img")) {
      expect(img.getAttribute("src")).not.toContain("evil.example");
    }
  });

  it("renders screenshots and WebM recordings with badges and delete action", async () => {
    vi.spyOn(api, "capsuleMedia").mockResolvedValue({
      items: [
        {
          id: "med_img",
          capsuleId: readyCapsule.id,
          kind: "screenshot",
          mediaType: "image/png",
          caption: "Checkout confirmed",
          urlPath: "/checkout",
          sizeBytes: 4096,
          createdBy: "agent",
          createdAt: "2026-06-01T12:00:00Z",
          contentUrl: "/capsules/cap_screen_1/media/med_img",
        },
        {
          id: "med_vid",
          capsuleId: readyCapsule.id,
          kind: "recording",
          mediaType: "video/webm",
          caption: "Login walkthrough",
          urlPath: "/login",
          sizeBytes: 256000,
          durationMs: 14000,
          createdBy: "operator",
          createdAt: "2026-06-01T12:01:00Z",
          contentUrl: "/capsules/cap_screen_1/media/med_vid",
        },
      ],
    });
    const delSpy = vi.spyOn(api, "deleteCapsuleMedia").mockResolvedValue(undefined);

    withQueryClient(<ProofOfWorkGallery capsuleId={readyCapsule.id} />);

    await screen.findByText("Checkout confirmed");
    expect(screen.getByText("Agent")).toBeTruthy();
    expect(screen.getByText("You")).toBeTruthy();
    expect(screen.getByText("0:14")).toBeTruthy();
    expect(screen.getByLabelText("Login walkthrough").tagName).toBe("VIDEO");

    fireEvent.click(screen.getAllByRole("button", { name: "Delete" })[0]);
    await waitFor(() => {
      expect(delSpy).toHaveBeenCalledWith(readyCapsule.id, "med_img");
    });
  });
});

describe("ProjectScreenSettings", () => {
  it("toggles Browser Screen and updates egress mode", async () => {
    vi.spyOn(api, "capabilities").mockResolvedValue({
      providerVersion: "1.0",
      attach: true,
      run: true,
      git: true,
      pause: true,
      snapshot: true,
      clone: true,
      preview: true,
      screen: true,
      browse: true,
      delivery: true,
      resourceMetrics: false,
      isolation: "container",
    });
    vi.spyOn(api, "projectScreen").mockResolvedValue({
      enabled: false,
      egress: "public",
      resourceVersion: 3,
    });
    const updateSpy = vi.spyOn(api, "updateProjectScreen").mockResolvedValue({
      enabled: true,
      egress: "public",
      resourceVersion: 4,
    });

    withQueryClient(<ProjectScreenSettings projectId="prj_1" />);

    const checkbox = await screen.findByRole("checkbox");
    fireEvent.click(checkbox);

    await waitFor(() => {
      expect(updateSpy).toHaveBeenCalledWith("prj_1", {
        enabled: true,
        egress: "public",
        expectedResourceVersion: 3,
      });
    });
  });
});
