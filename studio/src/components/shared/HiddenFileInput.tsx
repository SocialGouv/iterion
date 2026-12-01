import type { ChangeEvent, RefObject } from "react";

/**
 * The file input a BUTTON drives: the operator presses the visible button,
 * which calls `inputRef.current.click()`, and never reaches the input itself.
 * It is therefore kept OUT of the accessibility tree — `aria-hidden` plus
 * `tabIndex={-1}` — and the button beside it carries the name.
 *
 * The two neighbouring shapes, and why neither belongs here:
 *
 *  - `className="hidden"` and nothing else: `display:none` hides it from
 *    assistive tech only while that class applies, so every net that reads
 *    the DOM (jsdom loads no stylesheet) sees a focusable file picker with no
 *    accessible name — axe `label`, and a source scan that can only stay
 *    quiet by exempting the whole `hidden` utility.
 *  - `sr-only` with an `aria-label`, for an input the operator DOES reach and
 *    operate (the drop zones of GateFileInput and AttachmentFieldInput): it
 *    must stay focusable and announce itself, so it must NOT use this
 *    component. `FileDropZone` owns that shape, where an enclosing <label>
 *    is what activates the input and the zone claims no role of its own.
 *
 * One component rather than the attribute pair repeated per call site, so the
 * pair cannot drift between them.
 */
export function HiddenFileInput({
  inputRef,
  accept,
  onChange,
  directory = false,
}: {
  /** The ref the driving button clicks. */
  inputRef: RefObject<HTMLInputElement | null>;
  /** `accept` attribute value, e.g. ".botz". */
  accept: string;
  onChange: (event: ChangeEvent<HTMLInputElement>) => void;
  /** Pick a whole folder (every file under it, with its relative path in
   *  `webkitRelativePath`) instead of one file. */
  directory?: boolean;
}) {
  // `webkitdirectory` is not in React's typed attribute set; the DOM takes it
  // as a plain attribute.
  const dirAttrs: Record<string, string> = directory ? { webkitdirectory: "", directory: "" } : {};
  return (
    <input
      ref={inputRef}
      type="file"
      accept={accept}
      className="hidden"
      aria-hidden="true"
      tabIndex={-1}
      onChange={onChange}
      multiple={directory || undefined}
      {...dirAttrs}
    />
  );
}
