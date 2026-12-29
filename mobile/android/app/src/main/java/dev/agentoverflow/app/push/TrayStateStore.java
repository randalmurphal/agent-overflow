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
 * Persistent per-tag revision and retraction-tombstone ledger for
 * {@link TrayNotifier}.
 *
 * <p>FCM does not guarantee delivery order. Storing the highest seen monotonic
 * revision per {@code <backend>|<id>} tag (bounded by expiry and a hard entry
 * cap) ensures a late raise cannot resurrect a retracted alert and an older
 * retraction cannot cancel a newer alert on the same slot.
 */
final class TrayStateStore {

    private static final String PREFS = "dev.agentoverflow.app.push.tray_state";
    private static final String KEY_STATE = "entries_json";
    private static final int MAX_ENTRIES = 512;
    /** Minimum tombstone retention when a retraction carries no explicit expiry. */
    private static final long DEFAULT_TOMBSTONE_MS = 3_600_000L;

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
        final boolean retracted;
        final long expiresAt;

        Entry(long rev, boolean retracted, long expiresAt) {
            this.rev = rev;
            this.retracted = retracted;
            this.expiresAt = expiresAt;
        }
    }

    private final KV kv;

    TrayStateStore(KV kv) {
        this.kv = kv;
    }

    static TrayStateStore forContext(Context context) {
        return new TrayStateStore(new PrefsKV(context));
    }

    /**
     * Checks whether an action for {@code tag} at {@code rev} should be
     * applied, updating the persisted high-water mark when accepted.
     *
     * <p>Rules:
     * <ul>
     *   <li>Expired non-retraction presentations ({@code expiresAt > 0 && nowMs > expiresAt}) are dropped.</li>
     *   <li>If {@code rev > 0} and {@code rev <= stored.rev}, the message is stale/reordered and dropped.</li>
     *   <li>Unversioned live-socket retractions ({@code retract && rev == 0}) are always accepted to clear the tray immediately without lowering the stored revision.</li>
     * </ul>
     */
    synchronized boolean accept(String tag, long rev, boolean retract, long expiresAtMs, long nowMs) {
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
        entries.put(tag, new Entry(keepRev, retract, keepExp));
        enforceCap(entries);
        save(entries);
        return true;
    }

    /** Removes all revision/tombstone entries belonging to a detached backend. */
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
                    out.put(tag, new Entry(
                            item.optLong("r", 0L),
                            item.optBoolean("x", false),
                            item.optLong("e", 0L)));
                }
            }
        } catch (JSONException ignored) {
            // Corrupt state starts clean rather than crashing push delivery.
        }
        return out;
    }

    private void save(Map<String, Entry> entries) {
        JSONObject obj = new JSONObject();
        try {
            for (Map.Entry<String, Entry> e : entries.entrySet()) {
                JSONObject item = new JSONObject();
                item.put("r", e.getValue().rev);
                item.put("x", e.getValue().retracted);
                item.put("e", e.getValue().expiresAt);
                obj.put(e.getKey(), item);
            }
        } catch (JSONException ignored) {
            return;
        }
        kv.put(KEY_STATE, obj.toString());
    }
}
