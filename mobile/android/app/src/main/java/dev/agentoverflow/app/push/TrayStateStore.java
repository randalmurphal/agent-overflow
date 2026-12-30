package dev.agentoverflow.app.push;

import android.content.Context;
import android.content.SharedPreferences;

import org.json.JSONException;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.Comparator;
import java.util.HashMap;
import java.util.Iterator;
import java.util.List;
import java.util.Map;

/**
 * Process-wide persistent per-tag revision ledger for {@link TrayNotifier}.
 *
 * <p>Holds one monitor across revision checks and {@link TrayNotifier.Tray}
 * post/cancel calls so concurrent FCM and Capacitor threads cannot interleave
 * a stale raise after a newer retraction.
 */
final class TrayStateStore {

    private static final String PREFS = "dev.agentoverflow.app.push.tray_state";
    private static final String KEY_STATE = "entries_json";
    private static final int MAX_ENTRIES = 512;
    private static final long DEFAULT_TOMBSTONE_MS = 3_600_000L;

    private static volatile TrayStateStore INSTANCE;

    interface KV {
        String get(String key);

        void put(String key, String value);
    }

    static final class PrefsKV implements KV {
        private final SharedPreferences prefs;

        PrefsKV(Context context) {
            this.prefs = context.getApplicationContext().getSharedPreferences(PREFS, Context.MODE_PRIVATE);
        }

        @Override
        public String get(String key) {
            return prefs.getString(key, "");
        }

        @Override
        public void put(String key, String value) {
            prefs.edit().putString(key, value).apply();
        }
    }

    static final class MemoryKV implements KV {
        private final Map<String, String> map = new HashMap<>();

        @Override
        public String get(String key) {
            String v = map.get(key);
            return v == null ? "" : v;
        }

        @Override
        public void put(String key, String value) {
            map.put(key, value);
        }
    }

    private static final class Entry {
        final long rev;
        final long expiresAt;

        Entry(long rev, long expiresAt) {
            this.rev = rev;
            this.expiresAt = expiresAt;
        }
    }

    private final KV kv;

    TrayStateStore(KV kv) {
        this.kv = kv;
    }

    static TrayStateStore getInstance(Context context) {
        TrayStateStore current = INSTANCE;
        if (current != null) {
            return current;
        }
        synchronized (TrayStateStore.class) {
            if (INSTANCE == null) {
                INSTANCE = new TrayStateStore(new PrefsKV(context));
            }
            return INSTANCE;
        }
    }

    /**
     * Atomically checks revision/expiry, updates the persisted high-water mark,
     * and applies {@code tray.post} or {@code tray.cancel} under one monitor so
     * an older raise can never overtake a newer retraction.
     */
    synchronized void applyLocked(
            TrayNotifier.Tray tray,
            TrayNotifier.Action action,
            boolean foreground,
            long nowMs) {
        applyLocked(tray, action, foreground, nowMs, null);
    }

    /**
     * Atomically verifies optional grant authorization, checks revision/expiry,
     * updates the persisted high-water mark, and applies {@code tray.post} or
     * {@code tray.cancel} under the same monitor as {@link #clearBackendLocked}
     * so a concurrent detach can never be overtaken by an in-flight push.
     */
    synchronized void applyLocked(
            TrayNotifier.Tray tray,
            TrayNotifier.Action action,
            boolean foreground,
            long nowMs,
            TrayNotifier.AuthorizationCheck stillAuthorized) {
        if (stillAuthorized != null && !stillAuthorized.isAuthorized()) {
            return;
        }
        if (!acceptLocked(action.tag, action.rev, action.retract, action.expiresAt, nowMs)) {
            return;
        }
        if (action.retract) {
            tray.cancel(action.tag);
            return;
        }
        if (foreground) {
            return;
        }
        tray.post(action.presentation);
    }

    /** Atomically cancels active tray notifications and clears revision state for a detached backend. */
    synchronized void clearBackendLocked(AndroidTray tray, String backendId) {
        if (backendId == null || backendId.isEmpty()) {
            return;
        }
        if (tray != null) {
            tray.cancelForBackend(backendId);
        }
        clearBackend(backendId);
    }

    private boolean acceptLocked(String tag, long rev, boolean retract, long expiresAtMs, long nowMs) {
        if (!retract && expiresAtMs > 0 && nowMs > expiresAtMs) {
            return false;
        }
        Map<String, Entry> entries = load();
        pruneExpired(entries, nowMs);

        Entry existing = entries.get(tag);
        if (rev > 0 && existing != null && rev <= existing.rev) {
            return false;
        }

        long keepRev = rev > 0 ? rev : (existing != null ? existing.rev : 0L);
        long keepExp = expiresAtMs > 0 ? expiresAtMs : nowMs + DEFAULT_TOMBSTONE_MS;
        entries.put(tag, new Entry(keepRev, keepExp));
        enforceCap(entries);
        save(entries);
        return true;
    }

    synchronized void clearBackend(String backendId) {
        if (backendId == null || backendId.isEmpty()) {
            return;
        }
        String prefix = backendId + "|";
        Map<String, Entry> entries = load();
        boolean changed = false;
        Iterator<String> it = entries.keySet().iterator();
        while (it.hasNext()) {
            if (it.next().startsWith(prefix)) {
                it.remove();
                changed = true;
            }
        }
        if (changed) {
            save(entries);
        }
    }

    private static void pruneExpired(Map<String, Entry> entries, long nowMs) {
        Iterator<Map.Entry<String, Entry>> it = entries.entrySet().iterator();
        while (it.hasNext()) {
            Entry e = it.next().getValue();
            if (e.expiresAt > 0 && nowMs > e.expiresAt) {
                it.remove();
            }
        }
    }

    private static void enforceCap(Map<String, Entry> entries) {
        if (entries.size() <= MAX_ENTRIES) {
            return;
        }
        List<Map.Entry<String, Entry>> ordered = new ArrayList<>(entries.entrySet());
        ordered.sort(Comparator.comparingLong(e -> e.getValue().expiresAt));
        int toDrop = entries.size() - MAX_ENTRIES;
        for (int i = 0; i < toDrop; i++) {
            entries.remove(ordered.get(i).getKey());
        }
    }

    private Map<String, Entry> load() {
        Map<String, Entry> out = new HashMap<>();
        String raw = kv.get(KEY_STATE);
        if (raw == null || raw.isEmpty()) {
            return out;
        }
        try {
            JSONObject obj = new JSONObject(raw);
            Iterator<String> keys = obj.keys();
            while (keys.hasNext()) {
                String tag = keys.next();
                JSONObject item = obj.optJSONObject(tag);
                if (item != null) {
                    out.put(tag, new Entry(item.optLong("r", 0L), item.optLong("e", 0L)));
                }
            }
        } catch (JSONException ignored) {
        }
        return out;
    }

    private void save(Map<String, Entry> entries) {
        JSONObject obj = new JSONObject();
        try {
            for (Map.Entry<String, Entry> e : entries.entrySet()) {
                JSONObject item = new JSONObject();
                item.put("r", e.getValue().rev);
                item.put("e", e.getValue().expiresAt);
                obj.put(e.getKey(), item);
            }
        } catch (JSONException ignored) {
            return;
        }
        kv.put(KEY_STATE, obj.toString());
    }
}
