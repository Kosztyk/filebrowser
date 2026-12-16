import { operationID } from "@/utils/operationId";
import { useAuthStore } from "@/stores/auth";
import { renew, logout, ensureFreshToken } from "@/utils/auth";
import { baseURL } from "@/utils/constants";
import { encodePath } from "@/utils/url";

export class StatusError extends Error {
  constructor(
    message: any,
    public status?: number,
    public is_canceled?: boolean
  ) {
    super(message);
    this.name = "StatusError";
  }
}

export async function fetchURL(
  url: string,
  opts: ApiOpts,
  auth = true
): Promise<Response> {
  const target = new URL(`${baseURL}${url}`, window.location.origin);
  if (
    !url.startsWith("/api/") ||
    target.origin !== window.location.origin ||
    !target.pathname.startsWith(`${baseURL}/api/`)
  )
    throw new StatusError("Invalid API destination", 400);
  const authStore = useAuthStore();
  const sentToken = auth ? await ensureFreshToken() : "";
  const { headers: provided, ...rest } = opts || {};
  const headers = new Headers(provided);
  if (sentToken) headers.set("X-Auth", sentToken);
  else headers.delete("X-Auth");

  if (
    rest.method === "POST" &&
    /^\/api\/(archive\/(create|extract)|convertx\/convert|share|downloads|clamav\/scan)/.test(
      url
    ) &&
    !headers.has("Idempotency-Key")
  ) {
    headers.set("Idempotency-Key", operationID());
  }

  let res;
  try {
    res = await fetch(target.href, {
      ...rest,
      headers,
      mode: "same-origin",
      credentials: auth ? "same-origin" : "omit",
      redirect: "error",
    });
  } catch (e) {
    // Check if the error is an intentional cancellation
    if (e instanceof Error && e.name === "AbortError") {
      throw new StatusError("000 No connection", 0, true);
    }
    throw new StatusError("000 No connection", 0);
  }

  if (
    sentToken &&
    authStore.jwt === sentToken &&
    res.headers.get("X-Renew-Token") === "true"
  ) {
    await renew(authStore.jwt);
  }

  if (res.status < 200 || res.status > 299) {
    const body = await res.text();
    const error = new StatusError(
      body || `${res.status} ${res.statusText}`,
      res.status
    );

    if (auth && authStore.jwt === sentToken && res.status == 401) {
      logout();
    }

    throw error;
  }

  return res;
}

export async function fetchJSON<T>(url: string, opts?: any): Promise<T> {
  const res = await fetchURL(url, opts);

  return res.json() as Promise<T>;
}

export function removePrefix(url: string): string {
  url = url.split("/").splice(2).join("/");

  if (url === "") url = "/";
  if (url[0] !== "/") url = "/" + url;
  return url;
}

export function createURL(endpoint: string, searchParams = {}): string {
  let prefix = baseURL;
  if (!prefix.endsWith("/")) {
    prefix = prefix + "/";
  }
  const url = new URL(prefix + encodePath(endpoint), origin);
  url.search = new URLSearchParams(searchParams).toString();

  return url.toString();
}

// Paths here are already URL-encoded. The API splits on commas before
// decoding each entry, so encoded commas in filenames must survive that split.
export function downloadURL(
  endpoint: string,
  encodedPaths: string[],
  format: DownloadFormat,
  token?: string
) {
  const single = encodedPaths.length === 1;
  const target = new URL(
    baseURL + endpoint + (single ? encodedPaths[0] : "/"),
    window.location.origin
  );
  if (!single && encodedPaths.length)
    target.searchParams.set("files", encodedPaths.join(","));
  if (format) target.searchParams.set("algo", format);
  if (token) target.searchParams.set("token", token);
  return target.href;
}

export function setSafeTimeout(callback: () => void, delay: number): number {
  const MAX_DELAY = 86_400_000;
  let remaining = delay;

  function scheduleNext(): number {
    if (remaining <= MAX_DELAY) {
      return window.setTimeout(callback, remaining);
    } else {
      return window.setTimeout(() => {
        remaining -= MAX_DELAY;
        scheduleNext();
      }, MAX_DELAY);
    }
  }

  return scheduleNext();
}
