package dev.agentoverflow.app;

import android.app.Activity;
import android.content.Intent;
import android.net.Uri;
import android.provider.DocumentsContract;
import android.util.Base64;
import android.util.Log;

import androidx.activity.result.ActivityResult;

import com.getcapacitor.JSObject;
import com.getcapacitor.Plugin;
import com.getcapacitor.PluginCall;
import com.getcapacitor.PluginMethod;
import com.getcapacitor.annotation.ActivityCallback;
import com.getcapacitor.annotation.CapacitorPlugin;

import java.io.IOException;
import java.io.OutputStream;

/** Only the system picker supplies a destination. One save owns the stream
 * until finish or Activity teardown. No filesystem permission is required. */
@CapacitorPlugin(name = "FileSave")
public class FileSavePlugin extends Plugin {
    private boolean picking;
    private Uri destination;
    private OutputStream output;
    private int remaining;

    @PluginMethod
    public synchronized void begin(PluginCall call) {
        if (picking || destination != null) {
            call.reject("Finish the current download before saving another file.");
            return;
        }
        int size = call.getInt("size", -1);
        if (size < 0 || size > (256 << 20)) {
            call.reject("File exceeds the 256 MiB download limit.");
            return;
        }
        String mime = call.getString("mime", "");
        Intent intent = new Intent(Intent.ACTION_CREATE_DOCUMENT)
            .addCategory(Intent.CATEGORY_OPENABLE)
            .setType(mime.isEmpty() ? "application/octet-stream" : mime)
            .putExtra(Intent.EXTRA_TITLE, call.getString("name", "download"));
        remaining = size;
        picking = true;
        try {
            startActivityForResult(call, intent, "picked");
        } catch (RuntimeException e) {
            picking = false;
            call.reject("Could not open the file picker.", e);
        }
    }

    @ActivityCallback
    private synchronized void picked(PluginCall call, ActivityResult result) {
        if (!picking || call == null) return;
        picking = false;
        Uri uri = result.getData() == null ? null : result.getData().getData();
        if (result.getResultCode() == Activity.RESULT_OK && uri != null) {
            if (!"content".equals(uri.getScheme())) {
                call.reject("Choose a document location.");
                return;
            }
            destination = uri;
        }
        JSObject reply = new JSObject();
        reply.put("cancelled", destination == null);
        call.resolve(reply);
    }

    // Opening the document can block on a cloud provider. Do it on the
    // plugin thread, outside the activity callback (including empty files).
    private OutputStream stream() throws IOException {
        if (destination == null) throw new IOException("No destination selected");
        if (output == null) output = getContext().getContentResolver().openOutputStream(destination);
        if (output == null) throw new IOException("Could not open document");
        return output;
    }

    @PluginMethod
    public synchronized void write(PluginCall call) {
        try {
            String data = call.getString("data", "");
            if (data.length() > (256 << 10)) throw new IOException("Invalid chunk size");
            byte[] bytes = Base64.decode(data, Base64.NO_WRAP);
            if (bytes.length > remaining) throw new IOException("Download size changed");
            stream().write(bytes);
            remaining -= bytes.length;
            call.resolve();
        } catch (IOException | RuntimeException e) {
            call.reject("Could not write the document.", e);
        }
    }

    @PluginMethod
    public synchronized void finish(PluginCall call) {
        try {
            if (call.getBoolean("commit", false)) {
                if (remaining != 0) throw new IOException("Incomplete download");
                stream().close();
                destination = null;
                output = null;
            }
            call.resolve();
        } catch (IOException | RuntimeException e) {
            call.reject("Could not finish the download.", e);
        } finally {
            discard();
        }
    }

    private void discard() {
        if (output != null) {
            try {
                output.close();
            } catch (IOException | RuntimeException e) {
                Log.w("FileSave", "Closing partial download", e);
            }
            output = null;
        }
        if (destination != null) {
            try {
                if (!DocumentsContract.deleteDocument(getContext().getContentResolver(), destination)) {
                    Log.w("FileSave", "Could not remove partial download");
                }
            } catch (IOException | RuntimeException e) {
                Log.w("FileSave", "Removing partial download", e);
            }
            destination = null;
        }
    }

    @Override
    protected synchronized void handleOnDestroy() {
        picking = false;
        discard();
    }
}
