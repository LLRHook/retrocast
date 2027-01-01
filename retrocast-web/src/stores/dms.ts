import { create } from "zustand";
import { api } from "@/lib/api";
import { useUsersStore } from "@/stores/users";
import type { DMChannel } from "@/types";

const directRequests = new Map<string, Promise<DMChannel>>();

interface DMsState {
  getOrCreateDM: (recipientId: string) => Promise<DMChannel>;
  dms: Map<string, DMChannel>;
  showDMList: boolean;
  selectedDMId: string | null;
  fetchDMs: () => Promise<void>;
  addDM: (dm: DMChannel) => void;
  selectDM: (dmId: string | null) => void;
  toggleDMList: () => void;
  setShowDMList: (show: boolean) => void;
}

export const useDMsStore = create<DMsState>()((set, get) => ({
  dms: new Map(),
  showDMList: false,
  selectedDMId: null,

  getOrCreateDM: (recipientId) => {
    for (const dm of get().dms.values()) {
      if (dm.type === 1 && dm.recipients.some(user => user.id === recipientId)) {
        return Promise.resolve(dm);
      }
    }
    const pending = directRequests.get(recipientId);
    if (pending) return pending;

    const request = api.post<DMChannel>("/api/v1/users/@me/channels", { recipient_id: recipientId })
      .then(dm => {
        if (dm.type !== 1 || !dm.id || !dm.recipients?.some(user => user.id === recipientId)) {
          throw new Error("Unexpected conversation");
        }
        for (const user of dm.recipients) useUsersStore.getState().cacheFromUser(user);
        get().addDM(dm);
        return dm;
      })
      .finally(() => directRequests.delete(recipientId));
    directRequests.set(recipientId, request);
    return request;
  },

  fetchDMs: async () => {
    const previous = get().dms;
    const dms = await api.get<DMChannel[]>("/api/v1/users/@me/channels");
    const map = new Map<string, DMChannel>();
    const usersStore = useUsersStore.getState();
    for (const dm of dms) {
      map.set(dm.id, dm);
      // Cache DM recipients in user store
      for (const recipient of dm.recipients) {
        usersStore.cacheFromUser(recipient);
      }
    }
    // A list request started before creation can finish after the POST.
    for (const [id, dm] of get().dms) {
      if (!previous.has(id)) map.set(id, dm);
    }
    set({ dms: map });
  },

  addDM: (dm) => {
    set((state) => {
      const dms = new Map(state.dms);
      dms.set(dm.id, dm);
      return { dms };
    });
  },

  selectDM: (dmId) => {
    set({ selectedDMId: dmId });
  },

  toggleDMList: () => {
    set((state) => ({ showDMList: !state.showDMList }));
  },

  setShowDMList: (show) => {
    set({ showDMList: show });
  },
}));
