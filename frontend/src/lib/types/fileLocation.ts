import type { BackendKey } from '../transport/backendKey';

export interface FileLocation {
  backend: BackendKey;
  path: string;
  workspacePath: string;
  line: number;
  col: number;
}
