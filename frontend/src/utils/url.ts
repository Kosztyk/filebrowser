export function removeLastDir(url: string) {
  const arr = url.split("/");
  if (arr.pop() === "") {
    arr.pop();
  }

  return arr.join("/");
}

// this function is taken from mozilla
// https://developer.mozilla.org/en-US/docs/Web/JavaScript/Reference/Global_Objects/encodeURIComponent#Examples
export function encodeRFC5987ValueChars(str: string) {
  return (
    encodeURIComponent(str)
      // The following creates the sequences %27 %28 %29 %2A (Note that
      // the valid encoding of "*" is %2A, which necessitates calling
      // toUpperCase() to properly encode). Although RFC3986 reserves "!",
      // RFC5987 does not, so we do not need to escape it.
      .replace(
        /['()*]/g,
        (c) => `%${c.charCodeAt(0).toString(16).toUpperCase()}`
      )
      // The following are not required for percent-encoding per RFC5987,
      // so we can allow for a little better readability over the wire: |`^
      .replace(/%(7C|60|5E)/g, (str, hex) =>
        String.fromCharCode(parseInt(hex, 16))
      )
  );
}

export function encodePath(str: string) {
  return str
    .split("/")
    .map((v) => encodeURIComponent(v))
    .join("/");
}

export default {
  encodeRFC5987ValueChars,
  removeLastDir,
  encodePath,
};

export function isWebLink(value: unknown): value is string {
  if (typeof value !== "string" || !/^https?:\/\//i.test(value)) return false;
  try {
    const target = new URL(value);
    return !target.username && !target.password && Boolean(target.hostname);
  } catch {
    return false;
  }
}

export function requestLink(value: string, base: string): string {
  const prefix = base + "/request/";
  if (
    typeof value !== "string" ||
    !value.startsWith(prefix) ||
    !/^[a-f0-9]{32}\.[a-f0-9]{64}$/.test(value.slice(prefix.length))
  ) {
    throw new Error("Invalid file request link");
  }
  const link = new URL(value, window.location.origin);
  if (link.origin !== window.location.origin)
    throw new Error("Invalid file request destination");
  return link.href;
}

export function loginDestination(value: unknown) {
  return typeof value === "string" &&
    /^\/(?:files|workspace|settings|share)(?:[/?#]|$)/.test(value) &&
    !value.includes("\\")
    ? value
    : "/files/";
}
