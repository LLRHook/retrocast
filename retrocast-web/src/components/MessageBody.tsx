import { lazy, memo, Suspense } from "react";

type Props = { content: string };

function PlainBody({ content }: Props) {
  return (
    <div className="text-sm text-text-secondary">
      <p className="my-0">{content}</p>
    </div>
  );
}

// Do not hold up the inbox or a text-only conversation for the Markdown parser.
// An unavailable chunk still leaves a readable, React-escaped copy of the text.
const MarkdownContent = lazy(() =>
  import("./MarkdownContent").catch(() => ({ default: PlainBody })),
);

// Conservative single-line prose only. Punctuation inside URLs, markup,
// numbered lists, leading spaces and line breaks go through the full parser.
const prose = /^\p{L}[\p{L}\p{M}\p{N} ,!?…'’-]*\.?$/u;

export default memo(function MessageBody({ content }: Props) {
  const plain = <PlainBody content={content} />;
  if (prose.test(content)) return plain;
  return (
    <Suspense fallback={plain}>
      <MarkdownContent content={content} />
    </Suspense>
  );
});
