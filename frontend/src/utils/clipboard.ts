// Based on code by the following links:
// https://stackoverflow.com/a/74528564
// https://web.dev/articles/async-clipboard

interface ClipboardArgs {
  text?: string;
  data?: ClipboardItems;
}

export async function copy(data: ClipboardArgs) {
  if (window.isSecureContext && navigator.clipboard) {
    if (data.text) return navigator.clipboard.writeText(data.text);
    if (data.data) return navigator.clipboard.write(data.data);
    throw new Error("No clipboard content supplied");
  }
  if (!data.text || !document.queryCommandSupported?.("copy"))
    throw new Error("Clipboard unavailable in this browser");

  const textarea = createTemporaryTextarea(data.text);
  const previous = document.activeElement;
  document.body.appendChild(textarea);
  try {
    textarea.focus();
    textarea.select();
    if (!document.execCommand("copy"))
      throw new Error("Clipboard write failed");
  } finally {
    textarea.remove();
    if (previous instanceof HTMLElement) previous.focus();
  }
}

export async function read() {
  if (window.isSecureContext && navigator.clipboard)
    return navigator.clipboard.readText();
  throw new Error("Clipboard unavailable in this browser");
}

const styles = {
  fontSize: "12pt",
  position: "fixed",
  top: 0,
  left: 0,
  width: "2em",
  height: "2em",
  padding: 0,
  margin: 0,
  border: "none",
  outline: "none",
  boxShadow: "none",
  background: "transparent",
};

function createTemporaryTextarea(text: string) {
  const textarea = document.createElement("textarea");
  textarea.value = text;
  textarea.setAttribute("readonly", "");
  Object.assign(textarea.style, styles);
  return textarea;
}
