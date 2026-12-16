// Run from the source root after installing the locked frontend dependencies.
const core = require("../frontend/node_modules/epubjs/lib/utils/core.js")
const assert = require("node:assert/strict")
for (const body of ["<package><metadata></package>", "<container><rootfiles>", "<root><a></b></root>"]) {
  assert.throws(() => core.parse(body, "application/xml", true))
}
assert.equal(core.parse("<container><rootfiles/></container>", "application/xml", true).documentElement.tagName, "container")
console.log("PASS EPUB XML parser rejected three malformed metadata samples and read a valid container")
