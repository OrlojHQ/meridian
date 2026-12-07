import { useMutation, useQueryClient } from "@tanstack/react-query";

import { api, normalizeAPIError } from "../api/client";
import type { Capsule } from "../api/generated/types.gen";
import { Button } from "./ui/Button";

export function RuntimeGoneNotice({
  capsule,
}: {
  capsule: Pick<Capsule, "id" | "projectId" | "resourceVersion" | "failure">;
}) {
  const client = useQueryClient();
  const expired = Boolean(capsule.failure?.startsWith("Capsule runtime expired"));
  const recreate = useMutation({
    mutationFn: () => api.lifecycle("retry", capsule.id, capsule.resourceVersion),
    onSuccess: async (updated) => {
      client.setQueryData(["capsule", capsule.id], updated);
      await Promise.all([
        client.invalidateQueries({ queryKey: ["capsule", capsule.id] }),
        client.invalidateQueries({ queryKey: ["capsules", capsule.projectId] }),
        client.invalidateQueries({ queryKey: ["threads", capsule.id] }),
        client.invalidateQueries({ queryKey: ["board"] }),
      ]);
    },
  });

  return (
    <section
      className="startup-tracker is-failed runtime-gone-notice"
      aria-label={expired ? "Runtime expired" : "Runtime removed"}
    >
      <div className="startup-heading">
        <h2>{expired ? "Runtime expired" : "Runtime removed"}</h2>
      </div>
      <p className="startup-reason" role="alert">
        {capsule.failure || "Capsule runtime was removed; workspace is no longer available."}
      </p>
      <p className="muted-copy runtime-gone-detail">
        The previous workspace and any uncommitted files were removed. Starting fresh creates a new
        runtime and workspace for this thread while keeping its conversation history.
      </p>
      <p className="startup-actions">
        <Button
          type="button"
          variant="primary"
          disabled={recreate.isPending}
          onClick={() => recreate.mutate()}
        >
          {recreate.isPending ? "Starting fresh…" : "Start fresh"}
        </Button>
      </p>
      {recreate.isError && (
        <p className="inline-error" role="alert">
          {normalizeAPIError(recreate.error).message}
        </p>
      )}
    </section>
  );
}
