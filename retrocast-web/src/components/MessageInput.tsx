import { useRef, useCallback, type KeyboardEvent } from "react";
import { api, ApiClientError } from "@/lib/api";
import type { Message, Attachment } from "@/types";

const TYPING_THROTTLE = 8000;

export interface MessageDraft {
  content: string;
  files: File[];
  sending: boolean;
  error: string;
}

interface MessageInputProps {
  channelId: string;
  channelName?: string;
  draft: MessageDraft;
  updateDraft: (patch: Partial<MessageDraft>) => void;
}

function ImagePreview({ file }: { file: File }) {
  const preview = useCallback((image: HTMLImageElement | null) => {
    if (!image) return;
    const url = URL.createObjectURL(file);
    image.src = url;
    return () => URL.revokeObjectURL(url);
  }, [file]);

  return <img ref={preview} alt={file.name} className="h-16 w-16 rounded object-cover" />;
}

export default function MessageInput({
  channelId,
  channelName,
  draft,
  updateDraft,
}: MessageInputProps) {
  const { content, sending, files: pendingFiles, error } = draft;
  const inFlight = useRef(false);
  const fileInputRef = useRef<HTMLInputElement>(null);
  const lastTypingRef = useRef(0);

  const sendTyping = useCallback(() => {
    const now = Date.now();
    if (now - lastTypingRef.current < TYPING_THROTTLE) return;
    lastTypingRef.current = now;
    api.post(`/api/v1/channels/${channelId}/typing`).catch(() => {});
  }, [channelId]);

  function handleInput(value: string) {
    updateDraft({ content: value, error: "" });
    if (value.length > 0) {
      sendTyping();
    }
  }

  async function handleSend() {
    const text = content.trim();
    if (sending || inFlight.current || !text) return;

    inFlight.current = true;
    updateDraft({ sending: true, error: "" });
    try {
      const attachmentIds: string[] = [];
      // Upload pending files first
      for (const file of pendingFiles) {
        const attachment = await api.upload<Attachment>(
          `/api/v1/channels/${channelId}/attachments`,
          file,
        );
        attachmentIds.push(attachment.id);
      }

      await api.post<Message>(`/api/v1/channels/${channelId}/messages`, {
        content: text,
        attachment_ids: attachmentIds,
      });

      updateDraft({ content: "", files: [], sending: false, error: "" });
      lastTypingRef.current = 0;
    } catch (err) {
      const denied = err instanceof ApiClientError && err.status === 403;
      updateDraft({
        sending: false,
        error: denied
          ? "You don’t have permission to send this message. Your draft is still here."
          : "Message not sent. Check your connection or attachments and try again.",
      });
    } finally {
      inFlight.current = false;
    }
  }

  function handleKeyDown(e: KeyboardEvent<HTMLTextAreaElement>) {
    if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent?.isComposing) {
      e.preventDefault();
      handleSend();
    }
  }

  function handleFileSelect(e: React.ChangeEvent<HTMLInputElement>) {
    const files = e.target.files;
    if (files && !sending) {
      updateDraft({ files: [...pendingFiles, ...Array.from(files)], error: "" });
    }
    e.target.value = "";
  }

  function removePendingFile(index: number) {
    updateDraft({ files: pendingFiles.filter((_, i) => i !== index), error: "" });
  }

  const placeholder = channelName
    ? `Message #${channelName}`
    : "Message this channel";

  return (
    <div className="shrink-0 px-4 pb-6">
      {error && <p role="alert" className="mb-2 rounded bg-red-500/10 px-3 py-2 text-sm text-red-200">{error}</p>}
      {pendingFiles.length > 0 && !content.trim() && (
        <p className="mb-2 text-sm text-text-muted">Add a message to send these files.</p>
      )}
      {/* Pending files with image previews */}
      {pendingFiles.length > 0 && (
        <div className="mb-2 flex max-h-32 flex-wrap gap-2 overflow-y-auto p-1">
          {pendingFiles.map((file, i) => {
            const isImage = file.type.startsWith("image/");
            return (
              <div
                key={`${file.name}-${i}`}
                className="relative flex items-center gap-1 rounded bg-bg-secondary p-1.5 text-sm text-text-secondary"
              >
                {isImage && <ImagePreview file={file} />}
                {!isImage && (
                  <span className="max-w-32 truncate px-1">{file.name}</span>
                )}
                <button
                  aria-label={`Remove ${file.name}`}
                  disabled={sending}
                  onClick={() => removePendingFile(i)}
                  className="absolute -right-1 -top-1 flex h-5 w-5 items-center justify-center rounded-full bg-red-500 text-xs text-white hover:bg-red-600"
                >
                  x
                </button>
              </div>
            );
          })}
        </div>
      )}

      <div className="flex items-end gap-2 rounded-lg bg-bg-input px-4 py-2">
        <button
          disabled={sending}
          onClick={() => fileInputRef.current?.click()}
          className="mb-1.5 shrink-0 text-text-muted hover:text-text-primary"
          title="Upload a file"
        >
          <svg
            width="24"
            height="24"
            viewBox="0 0 24 24"
            fill="currentColor"
          >
            <path d="M12 2a1 1 0 0 1 1 1v8h8a1 1 0 1 1 0 2h-8v8a1 1 0 1 1-2 0v-8H3a1 1 0 1 1 0-2h8V3a1 1 0 0 1 1-1Z" />
          </svg>
        </button>
        <input
          ref={fileInputRef}
          type="file"
          className="hidden"
          onChange={handleFileSelect}
          multiple
        />

        <textarea
          value={content}
          onChange={(e) => handleInput(e.target.value)}
          onKeyDown={handleKeyDown}
          placeholder={placeholder}
          disabled={sending}
          rows={1}
          className="mb-1 max-h-48 min-h-[24px] min-w-0 flex-1 resize-none field-sizing-content overflow-y-auto bg-transparent text-sm text-text-primary placeholder:text-text-muted focus:outline-none"
        />
        <button
          type="button"
          onClick={handleSend}
          disabled={sending || !content.trim()}
          className="shrink-0 rounded bg-accent px-3 py-1.5 text-sm font-medium text-white hover:bg-accent-hover disabled:bg-transparent disabled:text-text-secondary"
        >
          {sending ? "Sending…" : error ? "Retry" : "Send"}
        </button>
      </div>
    </div>
  );
}
