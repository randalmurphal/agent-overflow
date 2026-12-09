package dev.agentoverflow.app.update;

import android.app.Activity;
import android.content.ActivityNotFoundException;
import android.content.Context;
import android.content.Intent;
import android.content.pm.PackageInfo;
import android.content.pm.PackageInstaller;
import android.content.pm.PackageManager;
import android.net.Uri;
import android.os.Build;
import android.provider.Settings;
import android.util.Log;

import androidx.activity.result.ActivityResult;
import androidx.core.app.NotificationManagerCompat;

import com.getcapacitor.JSObject;
import com.getcapacitor.Plugin;
import com.getcapacitor.PluginCall;
import com.getcapacitor.PluginMethod;
import com.getcapacitor.annotation.ActivityCallback;
import com.getcapacitor.annotation.CapacitorPlugin;

import java.io.IOException;
import java.io.OutputStream;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;

import dev.agentoverflow.app.BundlePlugin;
import okhttp3.OkHttpClient;

/**
 * In-app APK updates for the sideloaded shell
 * ({@code frontend/src/lib/native/apkUpdate.ts}).
 *
 * <p><b>Trust boundary.</b> The page decides WHEN (a paired computer
 * advertised a newer {@code shellBuild} with a release {@code bundleVersion},
 * and the person tapped Update) and names only the release version. This
 * plugin decides everything else: the URL ({@link ApkRelease}), the
 * transport, the size bound and the install. {@code install} and
 * {@code confirmInstall} run only while this Activity is resumed, so page
 * code running in the background cannot start an install that restarts the
 * app out from under the person. Integrity is the platform's: the session is
 * restricted to this package ({@code setAppPackageName}), and
 * {@code PackageInstaller} verifies the APK signature, requires the installed
 * app's signing key and refuses a lower {@code versionCode}.
 *
 * <p>On Android 12+ the session asks for {@code USER_ACTION_NOT_REQUIRED}:
 * Android installs silently when its conditions hold (this app is the
 * installer of record and holds {@code UPDATE_PACKAGES_WITHOUT_USER_ACTION})
 * and otherwise reports {@code STATUS_PENDING_USER_ACTION}, which the card
 * turns into "Confirm update" ({@link ApkInstallReceiver}).
 *
 * <p>The APK streams from GitHub straight into the session; its bytes never
 * cross the Capacitor bridge. All state is the process-scoped {@link #FLOW}:
 * one update at a time, published to the page as {@code state} events
 * (phase, version, progress, and how a flow ended), so a reloaded page or a
 * recreated Activity reads what is really in flight.
 */
@CapacitorPlugin(name = "ApkUpdate")
public class ApkUpdatePlugin extends Plugin {

    static final ApkUpdateFlow<Intent> FLOW = new ApkUpdateFlow<>();

    private static final ExecutorService IO = Executors.newSingleThreadExecutor();
    private static OkHttpClient client;
    /** The plugin whose Activity is resumed, or null. */
    private static volatile ApkUpdatePlugin resumed;

    private final ApkUpdateFlow.Listener listener = this::emit;

    @Override
    public void load() {
        FLOW.listen(listener);
        // The app is open again, so the "tap to open" notice has done its job.
        NotificationManagerCompat.from(getContext()).cancel(PackageReplacedReceiver.TAG, 0);
    }

    @Override
    protected void handleOnResume() {
        super.handleOnResume();
        resumed = this;
        reconcile();
    }

    @Override
    protected void handleOnPause() {
        if (resumed == this) {
            resumed = null;
        }
        super.handleOnPause();
    }

    @Override
    protected void handleOnDestroy() {
        if (resumed == this) {
            resumed = null;
        }
        FLOW.unlisten(listener);
        // No download continues without the app: an install is only ever
        // committed from a tap in a running app.
        ApkDownload download = FLOW.download();
        if (download != null) {
            download.cancel();
        }
        super.handleOnDestroy();
    }

    /** What is installed, whether installs are allowed, and what is in flight. */
    @PluginMethod
    public void state(PluginCall call) {
        reconcile();
        JSObject answer = snapshot(FLOW.snapshot());
        answer.put("versionCode", BundlePlugin.versionCode(getContext()));
        answer.put("versionName", versionName(getContext()));
        answer.put("canRequestInstalls", canRequestInstalls());
        call.resolve(answer);
    }

    /**
     * Open Android's "Install unknown apps" screen for this app and answer,
     * once the person comes back, whether installs are now allowed.
     */
    @PluginMethod
    public void openInstallSettings(PluginCall call) {
        Intent intent = new Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,
                Uri.parse("package:" + getContext().getPackageName()));
        try {
            startActivityForResult(call, intent, "installSettingsClosed");
        } catch (RuntimeException unavailable) {
            call.reject("Android could not open the install permission screen: " + unavailable.getMessage());
        }
    }

    @ActivityCallback
    private void installSettingsClosed(PluginCall call, ActivityResult result) {
        if (call == null) {
            return;
        }
        JSObject answer = new JSObject();
        answer.put("canRequestInstalls", canRequestInstalls());
        call.resolve(answer);
    }

    /** Download release {@code version}'s APK and commit it. */
    @PluginMethod
    public void install(PluginCall call) {
        String version = call.getString("version", "");
        if (!ApkRelease.isRelease(version)) {
            call.reject("\"" + version + "\" is not a published Agent Overflow release.", "invalid-version");
            return;
        }
        if (resumed != this) {
            call.reject("Open Agent Overflow to update it.", "not-foreground");
            return;
        }
        if (!canRequestInstalls()) {
            call.reject("Allow Agent Overflow to install apps first.", "permission-needed");
            return;
        }
        ApkDownload download = new ApkDownload(client(), ApkRelease.MAX_BYTES, ApkRelease::isAllowedUrl);
        if (!FLOW.start(version, download)) {
            call.reject("An update is already in progress.", "busy");
            return;
        }
        Context context = getContext().getApplicationContext();
        try {
            IO.execute(() -> run(context, call, version, download));
        } catch (RuntimeException rejected) {
            String message = "The update could not start: " + rejected.getMessage();
            FLOW.ended(download, ApkUpdateFlow.Outcome.FAILED, message);
            call.reject(message);
        }
    }

    /** Show Android's confirmation screen again for the waiting session. */
    @PluginMethod
    public void confirmInstall(PluginCall call) {
        if (resumed != this) {
            call.reject("Open Agent Overflow to confirm the update.", "not-foreground");
            return;
        }
        if (FLOW.confirmation() == null) {
            call.reject("No update is waiting for confirmation.", "not-waiting");
            return;
        }
        Activity activity = getActivity();
        activity.runOnUiThread(() -> {
            String failure = launchConfirmation(activity);
            if (failure == null) {
                call.resolve();
            } else {
                call.reject(failure);
            }
        });
    }

    /**
     * Cancel a download, or abandon a session waiting on Android's
     * confirmation. A session Android is already installing cannot be.
     */
    @PluginMethod
    public void cancel(PluginCall call) {
        boolean cancelled = false;
        ApkDownload download = FLOW.download();
        if (download != null) {
            download.cancel();
            cancelled = true;
        } else {
            int sessionId = FLOW.cancelConfirmation();
            if (sessionId != ApkUpdateFlow.NO_SESSION) {
                cancelled = true;
                try {
                    getContext().getPackageManager().getPackageInstaller().abandonSession(sessionId);
                } catch (RuntimeException gone) {
                    Log.w("ApkUpdate", "could not abandon update session " + sessionId, gone);
                }
                disarm(getContext(), sessionId);
            }
        }
        JSObject answer = new JSObject();
        answer.put("cancelled", cancelled);
        call.resolve(answer);
    }

    /** Called by {@link ApkInstallReceiver} once a confirmation is waiting. */
    static void confirmIfResumed() {
        ApkUpdatePlugin plugin = resumed;
        Activity activity = plugin == null ? null : plugin.getActivity();
        if (activity == null) {
            return;
        }
        String failure = launchConfirmation(activity);
        if (failure != null) {
            Log.w("ApkUpdate", failure);
        }
    }

    /** Launch the waiting confirmation from a resumed Activity. Answers the failure, or null. */
    private static String launchConfirmation(Activity activity) {
        Intent confirmation = FLOW.confirmation();
        if (confirmation == null) {
            return "No update is waiting for confirmation.";
        }
        try {
            // The marker's freshness counts from the person's confirmation.
            new ApkUpdateMarker(activity.getNoBackupFilesDir()).arm(FLOW.sessionId(), FLOW.version(), System.currentTimeMillis());
            activity.startActivity(confirmation);
            return null;
        } catch (ActivityNotFoundException | SecurityException | IOException refused) {
            return "Android could not show the update confirmation: " + refused.getMessage();
        }
    }

    private void run(Context context, PluginCall call, String version, ApkDownload download) {
        PackageInstaller installer = context.getPackageManager().getPackageInstaller();
        PackageInstaller.Session[] session = new PackageInstaller.Session[1];
        int[] sessionId = {ApkUpdateFlow.NO_SESSION};
        boolean committed = false;
        try {
            download.fetch(ApkRelease.downloadUrl(version), version, total -> {
                sessionId[0] = installer.createSession(params(context, total));
                session[0] = installer.openSession(sessionId[0]);
                return sessionStream(session[0]);
            }, (written, total) -> FLOW.progress(download, written, total));
            if (!FLOW.committing(download, sessionId[0])) {
                throw new ApkDownload.Cancelled();
            }
            // From here the session belongs to Android: cancel no longer
            // applies until it asks for confirmation, and status events end it.
            new ApkUpdateMarker(context.getNoBackupFilesDir()).arm(sessionId[0], version, System.currentTimeMillis());
            session[0].commit(ApkInstallReceiver.statusIntent(context, sessionId[0]).getIntentSender());
            committed = true;
            call.resolve();
        } catch (ApkDownload.Cancelled cancelled) {
            FLOW.ended(download, ApkUpdateFlow.Outcome.CANCELED, "");
            call.reject(cancelled.getMessage(), "cancelled");
        } catch (IOException | RuntimeException failure) {
            String message = failure.getMessage() == null ? "The update failed." : failure.getMessage();
            // Whichever applies: the download, or a session that never committed.
            FLOW.ended(download, ApkUpdateFlow.Outcome.FAILED, message);
            if (FLOW.endSession(sessionId[0], ApkUpdateFlow.Outcome.FAILED, message)) {
                disarm(context, sessionId[0]);
            }
            call.reject(message);
        } finally {
            if (session[0] != null) {
                if (!committed) {
                    session[0].abandon();
                }
                session[0].close();
            } else if (sessionId[0] != ApkUpdateFlow.NO_SESSION) {
                // Created but never opened: abandon it by id.
                try {
                    installer.abandonSession(sessionId[0]);
                } catch (RuntimeException gone) {
                    Log.w("ApkUpdate", "could not abandon update session " + sessionId[0], gone);
                }
            }
        }
    }

    /**
     * End the flow when its session no longer exists: the person left
     * Android's confirmation with Home and it was cleaned up, or Android
     * dropped it. Without this the card would wait on it forever.
     */
    private void reconcile() {
        int sessionId = FLOW.sessionId();
        if (sessionId == ApkUpdateFlow.NO_SESSION) {
            return;
        }
        PackageInstaller installer = getContext().getPackageManager().getPackageInstaller();
        if (installer.getSessionInfo(sessionId) == null && FLOW.sessionGone(sessionId)) {
            disarm(getContext(), sessionId);
        }
    }

    private void emit(ApkUpdateFlow.Snapshot snapshot) {
        notifyListeners("state", snapshot(snapshot));
    }

    private static JSObject snapshot(ApkUpdateFlow.Snapshot snapshot) {
        JSObject event = new JSObject();
        event.put("phase", snapshot.phase.wire);
        event.put("version", snapshot.version);
        event.put("written", snapshot.written);
        event.put("total", snapshot.total);
        event.put("outcome", snapshot.outcome.wire);
        event.put("message", snapshot.message);
        return event;
    }

    private static void disarm(Context context, int sessionId) {
        if (!new ApkUpdateMarker(context.getNoBackupFilesDir()).disarm(sessionId)) {
            Log.w("ApkUpdate", "could not clear the pending update marker");
        }
    }

    private static synchronized OkHttpClient client() {
        if (client == null) {
            client = ApkDownload.client(new OkHttpClient());
        }
        return client;
    }

    private static PackageInstaller.SessionParams params(Context context, long total) {
        PackageInstaller.SessionParams params = new PackageInstaller.SessionParams(
                PackageInstaller.SessionParams.MODE_FULL_INSTALL);
        // A session for this package only: an APK naming any other package
        // is refused by the installer.
        params.setAppPackageName(context.getPackageName());
        params.setInstallReason(PackageManager.INSTALL_REASON_USER);
        if (total > 0) {
            params.setSize(total);
        }
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            // Silent when Android's conditions hold; otherwise Android
            // reports PENDING_USER_ACTION and the person confirms.
            params.setRequireUserAction(PackageInstaller.SessionParams.USER_ACTION_NOT_REQUIRED);
        }
        return params;
    }

    /** The session's write stream, synced to disk before it closes. */
    private static OutputStream sessionStream(PackageInstaller.Session session) throws IOException {
        OutputStream inner = session.openWrite("base.apk", 0, -1);
        return new OutputStream() {
            @Override
            public void write(int b) throws IOException {
                inner.write(b);
            }

            @Override
            public void write(byte[] buffer, int offset, int length) throws IOException {
                inner.write(buffer, offset, length);
            }

            @Override
            public void flush() throws IOException {
                inner.flush();
            }

            @Override
            public void close() throws IOException {
                try {
                    session.fsync(inner);
                } finally {
                    inner.close();
                }
            }
        };
    }

    private boolean canRequestInstalls() {
        try {
            return getContext().getPackageManager().canRequestPackageInstalls();
        } catch (RuntimeException unavailable) {
            return false;
        }
    }

    @SuppressWarnings("deprecation")
    static String versionName(Context context) {
        try {
            PackageInfo info = context.getPackageManager().getPackageInfo(context.getPackageName(), 0);
            return info.versionName == null ? "" : info.versionName;
        } catch (PackageManager.NameNotFoundException | RuntimeException unavailable) {
            return "";
        }
    }
}
