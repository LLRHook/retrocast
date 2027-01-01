import { useEffect, useRef, useState } from "react";
import { api, ApiClientError } from "@/lib/api";
import { selectGuildChannels } from "@/lib/invite";
import { useAuthStore } from "@/stores/auth";
import { useDMsStore } from "@/stores/dms";
import { useGuildsStore } from "@/stores/guilds";
import AvatarView from "@/components/AvatarView";
import type { Member } from "@/types";

const PAGE_SIZE = 100;

function RecipientList({ guildId, busy, onPick }: {
  guildId: string;
  busy: boolean;
  onPick: (id: string) => void;
}) {
  const self = useAuthStore(s => s.user?.id);
  const [members, setMembers] = useState<Member[]>([]);
  const [offset, setOffset] = useState(0);
  const [more, setMore] = useState(false);
  const [loading, setLoading] = useState(true);
  const [failed, setFailed] = useState(false);
  const [attempt, setAttempt] = useState(0);
  const [filter, setFilter] = useState("");

  useEffect(() => {
    let active = true;
    api.get<Member[]>(`/api/v1/guilds/${guildId}/members?limit=${PAGE_SIZE}&offset=${offset}`)
      .then(page => {
        if (!active) return;
        setMembers(previous => {
          const byId = new Map(previous.map(m => [m.user_id, m]));
          for (const m of page) byId.set(m.user_id, m);
          return [...byId.values()];
        });
        setMore(page.length === PAGE_SIZE);
      })
      .catch(() => { if (active) setFailed(true); })
      .finally(() => { if (active) setLoading(false); });
    return () => { active = false; };
  }, [guildId, offset, attempt]);

  const search = filter.trim().toLowerCase();
  const matches = members.filter(m => m.user_id !== self &&
    [m.nickname, m.user?.display_name, m.user?.username].some(name => name?.toLowerCase().includes(search)));

  return (
    <>
      <input
        aria-label="Find a member"
        placeholder="Find a member"
        value={filter}
        onChange={e => setFilter(e.target.value)}
        className="my-2 w-full rounded bg-bg-input px-2 py-2 text-sm text-text-primary"
      />
      {matches.map(m => {
        const name = m.nickname || m.user?.display_name || m.user?.username || "Member";
        return (
          <button
            key={m.user_id}
            disabled={busy}
            onClick={() => onPick(m.user_id)}
            className="flex w-full items-center gap-2 rounded p-2 text-left hover:bg-white/10 disabled:opacity-60"
          >
            <AvatarView userId={m.user_id} displayName={name} avatarHash={m.user?.avatar_hash ?? null} size="md" />
            <span className="min-w-0">
              <span className="block truncate text-sm font-medium">{name}</span>
              {m.user?.username && <span className="block truncate text-xs text-text-secondary">@{m.user.username}</span>}
            </span>
          </button>
        );
      })}
      {loading ? <p role="status">Loading members…</p> : failed ? (
        <div role="alert">Couldn’t load members. <button className="underline" onClick={() => {
          setFailed(false);
          setLoading(true);
          setAttempt(n => n + 1);
        }}>Retry</button></div>
      ) : (
        <>
          {!matches.length && <p className="p-2 text-text-secondary">{search ? "No matches on this list." : "No other members here."}</p>}
          {more && <button className="w-full py-2 underline" onClick={() => {
            setLoading(true);
            setOffset(n => n + PAGE_SIZE);
          }}>Load more members</button>}
        </>
      )}
    </>
  );
}

export default function StartDM({ recipientId, onClose }: { recipientId?: string; onClose: (opened: boolean) => void }) {
  const guilds = useGuildsStore(s => s.guilds);
  const self = useAuthStore(s => s.user?.id);
  const [selected, setSelected] = useState("");
  const guildId = guilds.has(selected) ? selected : guilds.keys().next().value;
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const opening = useRef(false);
  useEffect(() => () => { opening.current = false; }, []);

  async function open(id: string) {
    if (!self || id === self || opening.current) return;
    opening.current = true;
    setBusy(true);
    setError("");
    try {
      const dm = await useDMsStore.getState().getOrCreateDM(id);
      // Closing the picker or leaving the profile cancels navigation.
      if (!opening.current) return;
      void selectGuildChannels(null);
      useDMsStore.setState({ showDMList: true, selectedDMId: dm.id });
      onClose(true);
    } catch (err) {
      setError(err instanceof ApiClientError && err.status === 403
        ? "You don’t have permission to message this member."
        : "Couldn’t open the conversation. Try again.");
    } finally {
      opening.current = false;
      setBusy(false);
    }
  }

  if (!self || self === recipientId) return null;
  return (
    <div className="space-y-2 text-sm text-text-primary">
      {recipientId ? (
        <button className="w-full rounded bg-accent py-2 font-medium text-white hover:bg-accent-hover disabled:opacity-60"
          disabled={busy} onClick={() => open(recipientId)}>
          {busy ? "Opening…" : "Message"}
        </button>
      ) : (
        <>
          <div className="flex items-center justify-between px-1">
            <strong>New message</strong>
            <button className="py-2 text-text-secondary hover:text-white" onClick={() => onClose(false)}>Cancel</button>
          </div>
          {guildId ? (
            <>
              <select aria-label="Shared server" value={guildId} disabled={busy}
                onChange={e => { setSelected(e.target.value); setError(""); }}
                className="w-full rounded bg-bg-input p-2">
                {[...guilds.values()].map(g => <option key={g.id} value={g.id}>{g.name}</option>)}
              </select>
              {busy && <p role="status">Opening conversation…</p>}
              {error && <p role="alert" ref={el => el?.scrollIntoView({ block: "nearest" })} className="text-red-300">{error}</p>}
              <RecipientList key={guildId} guildId={guildId} busy={busy} onPick={open} />
            </>
          ) : <p className="text-text-secondary">Join a server to find people to message.</p>}
        </>
      )}
      {recipientId && error && <p role="alert" className="text-red-300">{error}</p>}
    </div>
  );
}
