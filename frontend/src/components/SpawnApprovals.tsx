import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useRef, useState, type ReactNode } from "react";

import { api, normalizeAPIError } from "../api/client";
import type { CoordinationRequest } from "../api/generated/types.gen";
import { useFlipList } from "./ui/motion";

export function SpawnDecision({ request }: { request: CoordinationRequest }) {
  const queryClient = useQueryClient();
  const invalidate = async () => {
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: ["coordination-requests"] }),
      queryClient.invalidateQueries({ queryKey: ["thread-links"] }),
      queryClient.invalidateQueries({ queryKey: ["board"] }),
      queryClient.invalidateQueries({ queryKey: ["coordination-grant"] }),
    ]);
  };
  const approve = useMutation({
    mutationFn: () => api.approveCoordinationRequest(request),
    onSuccess: () => setLeaving("approve"),
    onError: () => setLeaving(""),
    onSettled: invalidate,
  });
  const deny = useMutation({
    mutationFn: () => api.denyCoordinationRequest(request),
    onSuccess: () => setLeaving("deny"),
    onError: () => setLeaving(""),
    onSettled: invalidate,
  });
  const pending = approve.isPending || deny.isPending;
  const [leaving, setLeaving] = useState<"" | "approve" | "deny">("");
  const error = approve.error ?? deny.error;
  return (
    <div className={`actions spawn-decision${leaving ? ` is-leaving is-${leaving}` : ""}`}>
      <button
        type="button"
        disabled={pending}
        onClick={() => approve.mutate()}
      >
        Approve spawn
      </button>
      <button
        type="button"
        className="danger"
        disabled={pending}
        onClick={() => deny.mutate()}
      >
        Deny
      </button>
      {error && (
        <p role="alert" className="inline-error">{normalizeAPIError(error).message}</p>
      )}
    </div>
  );
}

// A list of spawn approvals or subagent rows. Remaining rows glide into the
// gap when one is resolved or removed.
export function SpawnApprovalList({
  signature,
  className,
  label,
  children,
}: {
  signature: string;
  className?: string;
  label?: string;
  children: ReactNode;
}) {
  const ref = useRef<HTMLUListElement>(null);
  useFlipList(ref, "[data-flip-id]", "data-flip-id", signature, 280);
  return (
    <ul ref={ref} className={className} aria-label={label}>
      {children}
    </ul>
  );
}
