/** A run of highlighted code text and the class that paints it. */
export interface SpanSegment {
  text: string;
  /** `syntax-<name>` or '' for plain text. */
  className: string;
}
