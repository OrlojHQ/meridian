import { createContext, useContext } from "react";

export type RequestedWorkspaceFile = {
  path: string;
  line?: number;
  nonce: number;
};

export type CapsuleToolsActions = {
  openChanges: () => void;
  openFile: (path: string, line?: number) => void;
};

export const CapsuleToolsContext = createContext<CapsuleToolsActions | undefined>(undefined);

export function useCapsuleTools(): CapsuleToolsActions | undefined {
  return useContext(CapsuleToolsContext);
}
