// 极简 API 客户端：内存缓存 access token；sessionStorage 只在本标签页存活期内
// 保留刷新对（个人档 MVP 口径；HttpOnly cookie 会话属后续加固项，见 issue 评论）。

import type { Bundle } from "./types";

const BASE = process.env.NEXT_PUBLIC_API_BASE || "http://127.0.0.1:8080";
const K_BUNDLE = "superade.bundle";
const K_WS = "superade.workspace";

let memoryBundle: Bundle | null = null;

function loadBundle(): Bundle | null {
  if (memoryBundle) return memoryBundle;
  if (typeof window === "undefined") return null;
  try {
    const raw = sessionStorage.getItem(K_BUNDLE);
    if (raw) memoryBundle = JSON.parse(raw) as Bundle;
  } catch { /* 存储不可用就当未登录 */ }
  return memoryBundle;
}

export function saveBundle(b: Bundle | null): void {
  memoryBundle = b;
  if (typeof window === "undefined") return;
  if (b) sessionStorage.setItem(K_BUNDLE, JSON.stringify(b));
  else sessionStorage.removeItem(K_BUNDLE);
}

export function setWorkspace(id: string): void {
  if (typeof window !== "undefined") sessionStorage.setItem(K_WS, id);
}

export function getWorkspace(): string {
  if (typeof window === "undefined") return "";
  return sessionStorage.getItem(K_WS) || "";
}

export function isLoggedIn(): boolean {
  return loadBundle() !== null;
}

export class ApiError extends Error {
  code: string;
  status: number;
  details?: Record<string, unknown>;
  constructor(status: number, code: string, message: string, details?: Record<string, unknown>) {
    super(message);
    this.status = status;
    this.code = code;
    this.details = details;
  }
}

interface Envelope<T> {
  data?: T;
  error?: { code: string; message: string; details?: Record<string, unknown> };
}

export async function api<T>(
  method: string,
  path: string,
  body?: unknown,
  opts: { retry?: boolean } = {},
): Promise<T> {
  const bundle = loadBundle();
  const headers: Record<string, string> = {};
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (bundle) headers["Authorization"] = `Bearer ${bundle.access_token}`;
  const ws = getWorkspace();
  if (ws) headers["X-Workspace-ID"] = ws;

  const res = await fetch(BASE + "/api/v1" + path, {
    method,
    headers,
    body: body !== undefined ? JSON.stringify(body) : undefined,
    cache: "no-store",
  });

  if (res.status === 401 && bundle?.refresh_token && opts.retry !== false) {
    const rotated = await tryRefresh(bundle.refresh_token);
    if (rotated) {
      saveBundle(rotated);
      return api<T>(method, path, body, { retry: false });
    }
    saveBundle(null);
  }

  let payload: Envelope<T> | null = null;
  try {
    payload = (await res.json()) as Envelope<T>;
  } catch { /* 非 JSON（如静态资源）*/ }

  if (!res.ok) {
    const e = payload?.error;
    throw new ApiError(res.status, e?.code || "http_" + res.status, e?.message || res.statusText, e?.details);
  }
  return (payload?.data ?? (payload as unknown)) as T;
}

async function tryRefresh(refresh: string): Promise<Bundle | null> {
  try {
    const res = await fetch(BASE + "/api/v1/auth/refresh", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ refresh_token: refresh }),
    });
    if (!res.ok) return null;
    const env = (await res.json()) as Envelope<{ bundle: Bundle }>;
    return env.data?.bundle ?? null;
  } catch {
    return null;
  }
}

// 与 api() 同语义的动词快捷方式。
export const get = <T>(p: string) => api<T>("GET", p);
export const post = <T>(p: string, b?: unknown) => api<T>("POST", p, b ?? {});
export const put = <T>(p: string, b: unknown) => api<T>("PUT", p, b);
export const patch = <T>(p: string, b: unknown) => api<T>("PATCH", p, b);
export const del = <T>(p: string) => api<T>("DELETE", p);

export function fmtCost(microusd?: number | null): string {
  if (microusd === undefined || microusd === null) return "-";
  return "$" + (microusd / 1_000_000).toFixed(4);
}

export function fmtTokens(n: number): string {
  if (n >= 1_000_000) return (n / 1_000_000).toFixed(1) + "M";
  if (n >= 1_000) return (n / 1_000).toFixed(1) + "k";
  return String(n);
}
