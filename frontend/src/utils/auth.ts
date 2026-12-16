import { useAuthStore } from "@/stores/auth";
import router from "@/router";
import type { JwtPayload } from "jwt-decode";
import { jwtDecode } from "jwt-decode";
import { authMethod, baseURL, noAuth, logoutPage } from "./constants";
import { setSafeTimeout, StatusError } from "@/api/utils";
import cookie from "./cookie";

const privateRequest = {
  mode: "same-origin",
  redirect: "error",
  cache: "no-store",
} as const;

function sameSession(current: string, stored: string | null) {
  if (!stored) return false;
  if (current === stored) return true;
  try {
    // Another tab can renew the same session while our request is pending.
    // These claims are only used to avoid replacing a different local session.
    const { jti } = jwtDecode(current);
    return Boolean(jti && jti === jwtDecode(stored).jti);
  } catch {
    return false;
  }
}

function setDownloadCookie(token: string) {
  const secure = location.protocol === "https:" ? "; Secure" : "";
  const previous = localStorage.getItem("jwt");
  if (previous && cookie("auth") === previous) {
    // Remove the previous release's site-wide cookie only when it was ours.
    document.cookie = `auth=; Max-Age=0; Path=/; SameSite=Strict${secure}`;
  }
  const expiry = token ? "" : "; Max-Age=0";
  document.cookie = `auth=${token}; Path=${baseURL}/api/; SameSite=Strict${secure}${expiry}`;
}

function refreshInBackground(token: string) {
  if (!token || useAuthStore().jwt !== token) return;
  void ensureFreshToken().catch((error) => {
    // A transient connection failure should not revoke a resumable session.
    if (
      useAuthStore().jwt === token &&
      error instanceof StatusError &&
      error.status === 401
    )
      logout("session-expired");
  });
}

export function parseToken(token: string) {
  // falsy or malformed jwt will throw InvalidTokenError
  const data = jwtDecode<JwtPayload & { user: IUser }>(token);

  if (
    !Number.isSafeInteger(data.exp) ||
    !data.user ||
    !/^[\w-]+\.[\w-]+\.[\w-]+$/.test(token)
  )
    throw new Error("Invalid session response");

  setDownloadCookie(token);

  localStorage.setItem("jwt", token);

  const authStore = useAuthStore();
  authStore.jwt = token;
  authStore.setUser(data.user);

  // proxy auth with custom logout subject to unknown external timeout
  if (logoutPage !== "/login" && authMethod === "proxy") {
    console.warn("idle timeout disabled with proxy auth and custom logout");
    return;
  }

  if (authStore.logoutTimer) {
    clearTimeout(authStore.logoutTimer);
  }

  const timeout = data.exp! * 1000 - Date.now();
  authStore.setLogoutTimer(
    setSafeTimeout(() => refreshInBackground(token), Math.max(1000, timeout))
  );
}

export async function validateLogin() {
  const stored = localStorage.getItem("jwt");
  if (stored) await renew(stored);
}

export async function login(
  username: string,
  password: string,
  recaptcha: string
) {
  const data = { username, password, recaptcha };

  const res = await fetch(`${baseURL}/api/login`, {
    ...privateRequest,
    method: "POST",
    headers: {
      "Content-Type": "application/json",
    },
    body: JSON.stringify(data),
  });

  const body = await res.text();

  if (res.status === 200) {
    parseToken(body);
  } else {
    throw new StatusError(
      body || `${res.status} ${res.statusText}`,
      res.status
    );
  }
}

let renewal: Promise<void> | null = null;
let renewalToken = "";
export async function renew(jwt: string) {
  if (renewal && renewalToken === jwt) return renewal;
  renewalToken = jwt;
  const task = (async () => {
    const res = await fetch(`${baseURL}/api/renew`, {
      ...privateRequest,
      method: "POST",
      headers: { "X-Auth": jwt },
    });
    const body = await res.text();
    const auth = useAuthStore();
    if (
      (auth.jwt && auth.jwt !== jwt) ||
      !sameSession(jwt, localStorage.getItem("jwt"))
    )
      return;
    if (res.status !== 200)
      throw new StatusError(
        body || `${res.status} ${res.statusText}`,
        res.status
      );
    parseToken(body);
  })();
  renewal = task;
  try {
    await task;
  } finally {
    if (renewal === task) renewal = null;
  }
}
export async function ensureFreshToken(force = false) {
  const auth = useAuthStore();
  if (!auth.jwt) return "";
  let expires = 0;
  try {
    expires = (jwtDecode<JwtPayload>(auth.jwt).exp || 0) * 1000;
  } catch {
    throw new StatusError("Invalid session", 401);
  }
  const token = auth.jwt;
  if (!sameSession(token, localStorage.getItem("jwt")))
    throw new StatusError("Session changed in another tab", 401);
  if (force || expires - Date.now() < 5 * 60 * 1000) await renew(token);
  if (
    !sameSession(token, auth.jwt) ||
    !sameSession(token, localStorage.getItem("jwt"))
  )
    throw new StatusError("Session changed", 401);
  return auth.jwt;
}
let keepalive: number | undefined;
export function keepSessionAlive() {
  if (keepalive) return;
  keepalive = window.setInterval(() => {
    if (useAuthStore().isLoggedIn && document.visibilityState === "visible")
      refreshInBackground(useAuthStore().jwt);
  }, 60_000);
}

export async function signup(username: string, password: string) {
  const data = { username, password };

  const res = await fetch(`${baseURL}/api/signup`, {
    ...privateRequest,
    method: "POST",
    headers: {
      "Content-Type": "application/json",
    },
    body: JSON.stringify(data),
  });

  if (res.status !== 200) {
    const body = await res.text();
    throw new StatusError(
      body || `${res.status} ${res.statusText}`,
      res.status
    );
  }
}

export function logout(reason?: string) {
  const oldToken = useAuthStore().jwt;
  if (oldToken)
    void fetch(`${baseURL}/api/sessions?id=current`, {
      ...privateRequest,
      method: "DELETE",
      headers: { "X-Auth": oldToken },
      keepalive: true,
    }).catch(() => {});
  const authStore = useAuthStore();
  if (authStore.logoutTimer) clearTimeout(authStore.logoutTimer);
  authStore.clearUser();
  const stored = localStorage.getItem("jwt");
  if (!stored || sameSession(oldToken, stored)) {
    setDownloadCookie("");
    localStorage.removeItem("jwt");
  }
  if (noAuth) {
    window.location.reload();
  } else if (logoutPage !== "/login") {
    document.location.href = `${logoutPage}`;
  } else {
    if (typeof reason === "string" && reason.trim() !== "") {
      router.push({
        path: "/login",
        query: { "logout-reason": reason },
      });
    } else {
      router.push({
        path: "/login",
      });
    }
  }
}
