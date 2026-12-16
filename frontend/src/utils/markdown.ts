import DOMPurify from "dompurify";
import { Marked } from "marked";
import markedKatex from "marked-katex-extension";

const markdown = new Marked(
  markedKatex({
    output: "mathml",
    throwOnError: false,
    trust: false,
    maxSize: 64,
    maxExpand: 500,
  })
);

export async function renderMarkdown(source: string): Promise<string> {
  if (!DOMPurify.isSupported) {
    throw new Error("This browser does not support safe Markdown previews");
  }
  // Render untrusted documents as static HTML. Keep KaTeX MathML, but prevent
  // document styles, active controls and remote resources affecting the UI.
  return DOMPurify.sanitize(await markdown.parse(source), {
    USE_PROFILES: { html: true, mathMl: true },
    SANITIZE_NAMED_PROPS: true,
    FORBID_TAGS: [
      "style",
      "form",
      "input",
      "button",
      "select",
      "option",
      "textarea",
      "fieldset",
      "audio",
      "video",
      "source",
      "picture",
      "iframe",
      "object",
      "embed",
      "base",
      "link",
      "meta",
    ],
    FORBID_ATTR: [
      "style",
      "class",
      "autofocus",
      "contenteditable",
      "tabindex",
      "background",
      "srcset",
      "ping",
      "formaction",
      "poster",
      "src",
      "xlink:href",
    ],
  });
}
