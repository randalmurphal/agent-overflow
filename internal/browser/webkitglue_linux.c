//go:build linux && cgo && !gtk3 && !android && !server && !nogui

#include "webkitglue_linux.h"

#include <gtk/gtk.h>
#include <webkit/webkit.h>
#include <string.h>
#include <stdlib.h>

// Callbacks implemented in Go (webkit_cgo_linux.go).
extern void aoWebKitEvalDone(uint64_t call_id, char *json, char *err);
extern void aoWebKitSnapshotDone(uint64_t call_id, void *pixels, int width,
                                 int height, int stride, char *err);
extern void aoWebKitAllow(uint64_t page_id, void *decision, char *uri);
extern void aoWebKitConsole(uint64_t page_id, char *payload);
extern void aoWebKitPageInfo(uint64_t page_id, char *uri, char *title);
extern void aoWebKitDocumentCommitted(uint64_t page_id);
extern void aoWebKitPageLoading(uint64_t page_id, int loading);
extern void aoWebKitPageClosed(uint64_t page_id, uint64_t popup_id, uint64_t profile_id);
extern void aoWebKitPageCrashed(uint64_t page_id, uint64_t popup_id, uint64_t profile_id,
                                const char *reason);
extern uint64_t aoWebKitPopup(uint64_t opener_page_id, uint64_t opener_popup_id,
                              uint64_t profile_id, void *view, char *uri);
extern int aoWebKitPagePresented(uint64_t page_id);
extern void aoWebKitDownloadDestination(uint64_t profile_id, uint64_t page_id,
                                        uint64_t popup_id, uint64_t download_id,
                                        void *download, char *uri, char *suggested);
extern void aoWebKitDownloadProgress(uint64_t download_id, double received, double total,
                                     int state, char *path, char *error);
extern int aoWebKitKeyChord(uint64_t page_id, const char *key, int ctrl, int meta,
                            int alt, int shift, int held, int composing);
extern void aoWebKitFindDone(uint64_t call_id, int found, unsigned int match_count);

// The download states aoWebKitDownloadProgress maps onto the Go seam's
// (driver_events.go): canceled is WebKit's cancel, which only AO's makes, and
// failed any other error.
#define AO_DL_IN_PROGRESS 0
#define AO_DL_COMPLETED 1
#define AO_DL_CANCELED 2
#define AO_DL_FAILED 3

#define AO_PAGE_KEY "ao-page-id"
#define AO_OPENER_KEY "ao-opener-page-id"
#define AO_POPUP_KEY "ao-popup-id"
#define AO_PROFILE_KEY "ao-profile-id"
#define AO_SESSION_KEY "ao-session"
#define AO_DOWNLOAD_KEY "ao-download-id"
#define AO_FIND_CALLS_KEY "ao-find-calls"

static uint64_t ao_view_page_id(gpointer view) {
  return (uint64_t)GPOINTER_TO_SIZE(g_object_get_data(G_OBJECT(view), AO_PAGE_KEY));
}

// ao_view_popup_id is the number the Go side gave the view when WebKit
// created it as a popup (ao_create_view), zero for any other view. It names
// the popup before and after the Manager adopts it.
static uint64_t ao_view_popup_id(gpointer view) {
  return (uint64_t)GPOINTER_TO_SIZE(g_object_get_data(G_OBJECT(view), AO_POPUP_KEY));
}

// ao_view_policy_page_id names the page whose navigation policy answers for
// view: its own once the Manager has adopted it, and before that, for a
// popup, the page that opened it (set by ao_create_view). Zero refuses.
static uint64_t ao_view_policy_page_id(gpointer view) {
  uint64_t page_id = ao_view_page_id(view);
  if (page_id != 0) {
    return page_id;
  }
  return (uint64_t)GPOINTER_TO_SIZE(g_object_get_data(G_OBJECT(view), AO_OPENER_KEY));
}

// ao_view_profile_id reads the profile off the view's network session. A popup
// shares its opener's session through "related-view", so it answers the
// opener's profile before the Manager adopts it.
static uint64_t ao_view_profile_id(WebKitWebView *view) {
  WebKitNetworkSession *session = webkit_web_view_get_network_session(view);
  return session ? (uint64_t)GPOINTER_TO_SIZE(g_object_get_data(G_OBJECT(session), AO_PROFILE_KEY))
                 : 0;
}

// ---------------------------------------------------------------------------
// Host: the widget tree AO owns inside the Wails window.
//
//   GtkWindow
//   └── GtkOverlay
//       ├── main child : the Wails SPA WebKitWebView (unchanged, still live)
//       └── overlay 1..N : one AoViewHost per page, overflow hidden. A
//                          PRESENTED host fills the pane's visible clip rect
//                          (ALIGN_FILL + four margins); a PARKED one is an
//                          empty box at the overlay's origin (ALIGN_START, no
//                          margins, and a host measures 0x0).
//
// AoViewHost is the one widget a page view ever lives in. It allocates the
// view at EXACTLY the page's viewport — gtk_widget_allocate takes the size it
// is given, where a size request could never SHRINK a WebKitWebView (its
// natural size sticks at the largest-ever allocation) — under a translate +
// scale transform. That transform is the whole pane presentation: the page
// keeps its viewport and is drawn scaled to fit, centered by the offset, and
// GTK maps pointer input back through the same transform. Parked, the host
// clips the view at scale 1 to nothing, so a hidden page stays mapped with a
// real viewport and fresh snapshots, and costs the window no size (GtkOverlay
// measures its main child alone).
//
// A host is an overlay child from its first park to its close; hiding or
// showing it only moves its box. Moving it to another parent would unrealize
// the view, which drops the frame WebKit last drew, and the web process draws
// a new one only when the page changes, so a static page shown again would
// stay empty.
//
// MORE THAN ONE page can be presented at once — one per thread with a
// visible pane — so nothing here is "the presented view". A host belongs to
// its view (AO_HOST_KEY) and never to the process.
//
// Every view is g_object_ref_sink'd by the engine (ao_wk_view_new, and the
// popup handler below), so parenting it into its host and back out drops a
// PARENT's reference and can never destroy it. A view owns its host the same
// way: one sunk reference held as object data, dropped on close (or by the
// destroy notify if the view is finalized another way), and the host always
// leaves the tree before that reference goes.
// ---------------------------------------------------------------------------

#define AO_HOST_KEY "ao-view-host"

// The page size a host allocates before the Manager applies a viewport. It
// is applied on page creation, so this only covers the moments in between.
#define AO_HOST_DEFAULT_W 1280
#define AO_HOST_DEFAULT_H 720

typedef struct {
  GtkWidget parent;
  GtkWidget *view;
  gboolean presented;
  int page_w;
  int page_h;
  double scale;
  double off_x;
  double off_y;
} AoViewHost;

typedef struct {
  GtkWidgetClass parent;
} AoViewHostClass;

G_DEFINE_TYPE(AoViewHost, ao_view_host, GTK_TYPE_WIDGET)

static void ao_view_host_measure(GtkWidget *w, GtkOrientation orientation, int for_size,
                                 int *minimum, int *natural, int *minimum_baseline,
                                 int *natural_baseline) {
  (void)w;
  (void)orientation;
  (void)for_size;
  // A host asks for nothing: in the park that keeps the window's own size
  // request untouched, and in the overlay ALIGN_FILL hands it the margin box.
  *minimum = 0;
  *natural = 0;
  *minimum_baseline = -1;
  *natural_baseline = -1;
}

static void ao_view_host_size_allocate(GtkWidget *w, int width, int height, int baseline) {
  (void)width;
  (void)height;
  (void)baseline;
  AoViewHost *host = (AoViewHost *)w;
  if (host->view == NULL) {
    return;
  }
  GskTransform *t = gsk_transform_translate(NULL, &GRAPHENE_POINT_INIT((float)host->off_x, (float)host->off_y));
  t = gsk_transform_scale(t, (float)host->scale, (float)host->scale);
  gtk_widget_allocate(host->view, host->page_w, host->page_h, -1, t);
}

static void ao_view_host_dispose(GObject *object) {
  AoViewHost *host = (AoViewHost *)object;
  if (host->view != NULL) {
    gtk_widget_unparent(host->view);
    host->view = NULL;
  }
  G_OBJECT_CLASS(ao_view_host_parent_class)->dispose(object);
}

static void ao_view_host_class_init(AoViewHostClass *klass) {
  GTK_WIDGET_CLASS(klass)->measure = ao_view_host_measure;
  GTK_WIDGET_CLASS(klass)->size_allocate = ao_view_host_size_allocate;
  G_OBJECT_CLASS(klass)->dispose = ao_view_host_dispose;
}

static void ao_view_host_init(AoViewHost *host) {
  host->page_w = AO_HOST_DEFAULT_W;
  host->page_h = AO_HOST_DEFAULT_H;
  host->scale = 1.0;
  gtk_widget_set_overflow(GTK_WIDGET(host), GTK_OVERFLOW_HIDDEN);
}

static GtkWidget *ao_overlay = NULL;
// The Wails SPA's own WebKitWebView, the widget a claimed chord hands
// keyboard focus to (ao_wk_focus_app). Weak: it is the window's.
static GtkWidget *ao_app_view = NULL;

// ao_find_web_view answers the first WebKitWebView in w's subtree.
static GtkWidget *ao_find_web_view(GtkWidget *w) {
  if (WEBKIT_IS_WEB_VIEW(w)) {
    return w;
  }
  for (GtkWidget *child = gtk_widget_get_first_child(w); child != NULL;
       child = gtk_widget_get_next_sibling(child)) {
    GtkWidget *found = ao_find_web_view(child);
    if (found != NULL) {
      return found;
    }
  }
  return NULL;
}

// ao_view_host answers a view's host, or NULL — a plain cast, never
// GTK_WIDGET(): glib warns on a NULL instance cast.
static AoViewHost *ao_view_host_of(GtkWidget *view) {
  return (AoViewHost *)g_object_get_data(G_OBJECT(view), AO_HOST_KEY);
}

// ao_host_for answers a view's host, creating it on the view's first park.
// The VIEW owns the host: one sunk reference held as object data, released by
// ao_host_forget on close or by the destroy notify if the view is finalized
// another way. The view is parented into the host here and stays there for
// the host's whole life.
static AoViewHost *ao_host_for(GtkWidget *view) {
  AoViewHost *host = ao_view_host_of(view);
  if (host != NULL) {
    return host;
  }
  host = g_object_new(ao_view_host_get_type(), NULL);
  g_object_set_data_full(G_OBJECT(view), AO_HOST_KEY, g_object_ref_sink(host), g_object_unref);
  host->view = view;
  gtk_widget_set_parent(view, GTK_WIDGET(host));
  return host;
}

// ao_host_detach takes a host out of the overlay, on its view's close.
static void ao_host_detach(AoViewHost *host) {
  GtkWidget *w = GTK_WIDGET(host);
  if (ao_overlay != NULL && gtk_widget_get_parent(w) == ao_overlay) {
    gtk_overlay_remove_overlay(GTK_OVERLAY(ao_overlay), w);
  }
}

// ao_host_in_overlay makes a host an overlay child, where it stays until its
// view closes (see the header for why it never moves).
static void ao_host_in_overlay(AoViewHost *host) {
  GtkWidget *w = GTK_WIDGET(host);
  if (gtk_widget_get_parent(w) != ao_overlay) {
    gtk_overlay_add_overlay(GTK_OVERLAY(ao_overlay), w);
  }
}

// ao_host_forget drops a view's host on the way to closing the view. The host
// leaves the tree FIRST: dropping the view's reference while a container still
// held one would leave an orphan host over the pane rect.
static void ao_host_forget(GtkWidget *view) {
  AoViewHost *host = ao_view_host_of(view);
  if (host == NULL) {
    return;
  }
  ao_host_detach(host);
  // Setting the data to NULL runs the destroy notify, which drops the view's
  // reference; the host's dispose unparents the view.
  g_object_set_data(G_OBJECT(view), AO_HOST_KEY, NULL);
}

static GThread *ao_main_thread = NULL;

int ao_wk_on_main_thread(void) {
  return ao_main_thread != NULL && g_thread_self() == ao_main_thread;
}

int ao_wk_host_attach(void *gtk_window) {
  ao_main_thread = g_thread_self();
  if (ao_overlay != NULL) {
    return 1;
  }
  GtkWindow *win = GTK_WINDOW(gtk_window);
  GtkWidget *existing = gtk_window_get_child(win);
  if (existing == NULL) {
    return 0;
  }
  // set_child(NULL) drops the window's last reference to the SPA view.
  g_object_ref(existing);
  gtk_window_set_child(win, NULL);
  GtkWidget *overlay = gtk_overlay_new();
  gtk_overlay_set_child(GTK_OVERLAY(overlay), existing);
  g_object_unref(existing);
  gtk_window_set_child(win, overlay);

  ao_overlay = overlay;
  // The SPA view sits in the Wails window's child (its box), which is the
  // overlay's main child now; no page view has been added yet.
  ao_app_view = ao_find_web_view(existing);
  if (ao_app_view != NULL) {
    g_object_add_weak_pointer(G_OBJECT(ao_app_view), (gpointer *)&ao_app_view);
  }
  return 1;
}

int ao_wk_focus_app(void) {
  if (ao_app_view == NULL) {
    return 0;
  }
  return gtk_widget_grab_focus(ao_app_view) ? 1 : 0;
}

void ao_wk_view_grab_focus(void *view) { gtk_widget_grab_focus(GTK_WIDGET(view)); }

int ao_wk_focus_holder(void *view) {
  GtkRoot *root = gtk_widget_get_root(GTK_WIDGET(view));
  GtkWidget *focus = root == NULL ? NULL : gtk_root_get_focus(root);
  if (focus == NULL) {
    return 0;
  }
  if (focus == GTK_WIDGET(view) || gtk_widget_is_ancestor(focus, GTK_WIDGET(view))) {
    return 1;
  }
  if (ao_app_view != NULL &&
      (focus == ao_app_view || gtk_widget_is_ancestor(focus, ao_app_view))) {
    return 2;
  }
  return 3;
}

int ao_wk_window_active(void *view) {
  GtkRoot *root = gtk_widget_get_root(GTK_WIDGET(view));
  return root != NULL && GTK_IS_WINDOW(root) && gtk_window_is_active(GTK_WINDOW(root)) ? 1 : 0;
}

void ao_wk_host_park(void *view) {
  if (ao_overlay == NULL) {
    return;
  }
  AoViewHost *host = ao_host_for(GTK_WIDGET(view));
  GtkWidget *w = GTK_WIDGET(host);
  ao_host_in_overlay(host);
  // Parked is drawn at scale 1 into an empty box; the presentation offset and
  // scale are a presented host's alone.
  host->presented = FALSE;
  host->scale = 1.0;
  host->off_x = 0;
  host->off_y = 0;
  gtk_widget_set_halign(w, GTK_ALIGN_START);
  gtk_widget_set_valign(w, GTK_ALIGN_START);
  gtk_widget_set_margin_start(w, 0);
  gtk_widget_set_margin_top(w, 0);
  gtk_widget_set_margin_end(w, 0);
  gtk_widget_set_margin_bottom(w, 0);
  gtk_widget_queue_allocate(w);
}

// ao_fill_at is the ONE positioning primitive for a host inside the overlay:
// ALIGN_FILL plus four margins, so the host is handed exactly the box the
// margins leave, growing and shrinking alike.
static void ao_fill_at(GtkWidget *w, int x, int y, int right, int bottom) {
  gtk_widget_set_halign(w, GTK_ALIGN_FILL);
  gtk_widget_set_valign(w, GTK_ALIGN_FILL);
  gtk_widget_set_margin_start(w, x < 0 ? 0 : x);
  gtk_widget_set_margin_top(w, y < 0 ? 0 : y);
  gtk_widget_set_margin_end(w, right < 0 ? 0 : right);
  gtk_widget_set_margin_bottom(w, bottom < 0 ? 0 : bottom);
}

int ao_wk_overlay_size(int *width, int *height) {
  if (ao_overlay == NULL) {
    return 0;
  }
  *width = gtk_widget_get_width(ao_overlay);
  *height = gtk_widget_get_height(ao_overlay);
  return 1;
}

void ao_wk_host_present(void *view, int clip_left, int clip_top,
                        int clip_right, int clip_bottom, int off_x, int off_y,
                        double scale) {
  if (ao_overlay == NULL) {
    return;
  }
  // No view is hidden on the way in. Two threads can each present a pane at
  // once, and the Manager already hides every page it does not want shown
  // (syncPanePresentation); evicting "the other one" here blanked a live pane.
  AoViewHost *host = ao_host_for(GTK_WIDGET(view));
  GtkWidget *w = GTK_WIDGET(host);
  int overlay_w = gtk_widget_get_width(ao_overlay);
  int overlay_h = gtk_widget_get_height(ao_overlay);
  ao_host_in_overlay(host);
  host->presented = TRUE;
  // The host is the clip box; the view is drawn inside it at the fitted
  // rect's offset from the clip, scaled (see header).
  ao_fill_at(w, clip_left, clip_top, overlay_w - clip_right, overlay_h - clip_bottom);
  host->off_x = off_x;
  host->off_y = off_y;
  host->scale = scale > 0.0 ? scale : 1.0;
  // A pane scrolling under a fixed header changes the offset while the clip
  // keeps its size, and nothing about the host's own box changed then, so
  // the re-allocation has to be asked for.
  gtk_widget_queue_allocate(w);
}

// ao_view_holds_focus answers whether the window's focus widget is the view
// or inside it.
static int ao_view_holds_focus(GtkWidget *view) {
  GtkRoot *root = gtk_widget_get_root(view);
  GtkWidget *focus = root == NULL ? NULL : gtk_root_get_focus(root);
  return focus != NULL && (focus == view || gtk_widget_is_ancestor(focus, view));
}

// ao_release_focus ends a page's hold on keyboard focus when the page stops
// being visible. A parked view stays mapped in the 1x1 clip and would go on
// taking every key unseen; a closed one leaves the window with no focus
// widget. Either way the focus goes to the SPA's webview, as a claimed
// chord's does (ao_wk_focus_app).
static int ao_release_focus(int held) {
  if (!held) {
    return 0;
  }
  return ao_wk_focus_app() ? 1 : -1;
}

int ao_wk_host_hide(void *view) {
  // Presentation ends with the park, which resets the offset and scale.
  int held = ao_view_holds_focus(GTK_WIDGET(view));
  ao_wk_host_park(view);
  return ao_release_focus(held);
}

// ao_wk_host_presented is read off the view's own host, never a pointer: more
// than one view answers yes at a time, which is exactly why no single "the
// presented view" pointer can live here.
int ao_wk_host_presented(void *view) {
  AoViewHost *host = ao_view_host_of(GTK_WIDGET(view));
  if (host == NULL || ao_overlay == NULL) {
    return 0;
  }
  return host->presented && gtk_widget_get_parent(GTK_WIDGET(host)) == ao_overlay ? 1 : 0;
}

int ao_wk_view_focus_presented(void *view) {
  if (!ao_wk_host_presented(view)) {
    return -1;
  }
  return gtk_widget_grab_focus(GTK_WIDGET(view)) ? 1 : 0;
}

// ---------------------------------------------------------------------------
// Downloads
// ---------------------------------------------------------------------------

static uint64_t ao_download_seq = 0;

// ao_downloads_started and ao_downloads_freed count every WebKitDownload
// WebKit started and every one finalized since the process began
// (ao_wk_download_counts). Both only grow, so a reader sees a download
// that came and went between two reads.
static gint ao_downloads_started = 0;
static gint ao_downloads_freed = 0;

static void ao_download_gone(gpointer data, GObject *download) {
  (void)data;
  (void)download;
  g_atomic_int_inc(&ao_downloads_freed);
}

void ao_wk_download_counts(int *started, int *freed) {
  // Freed first: a download is counted started before it can be freed.
  *freed = g_atomic_int_get(&ao_downloads_freed);
  *started = g_atomic_int_get(&ao_downloads_started);
}

// ao_download_destination hands the download to the Go side, which names
// the staged file it is written to (the app's staging directory in the
// user's Downloads folder) and nowhere else, with none canceling it before a
// byte is written, and reports it: the suggested filename the Manager
// sanitizes only exists once the response headers have been seen. Naming the
// file is file system work, so the decision is left open here and completed
// on a later turn of this thread (ao_wk_download_decide).
static gboolean ao_download_destination(WebKitDownload *download, gchar *suggested,
                                        gpointer data) {
  (void)data;
  uint64_t id = (uint64_t)GPOINTER_TO_SIZE(g_object_get_data(G_OBJECT(download), AO_DOWNLOAD_KEY));
  // The Go side owns the download from here until it releases it, so a
  // cancel arriving after the page closed cannot reach a freed object. A
  // download that fails before this is never the Go side's, and WebKit
  // frees it.
  g_object_ref(download);
  // WebKitGTK 6.0 offers no download -> session accessor; the session rode
  // in on the download when it started.
  WebKitNetworkSession *session = g_object_get_data(G_OBJECT(download), AO_SESSION_KEY);
  uint64_t profile_id =
      session ? (uint64_t)GPOINTER_TO_SIZE(g_object_get_data(G_OBJECT(session), AO_PROFILE_KEY)) : 0;
  WebKitWebView *view = webkit_download_get_web_view(download);
  WebKitURIRequest *request = webkit_download_get_request(download);
  const char *uri = request ? webkit_uri_request_get_uri(request) : NULL;
  aoWebKitDownloadDestination(profile_id, view ? ao_view_page_id(view) : 0,
                              view ? ao_view_popup_id(view) : 0, id, download,
                              uri ? g_strdup(uri) : NULL,
                              suggested ? g_strdup(suggested) : NULL);
  return TRUE;
}

// ao_download_total is the size the response announced, 0 when it announced
// none or has not arrived.
static double ao_download_total(WebKitDownload *download) {
  WebKitURIResponse *response = webkit_download_get_response(download);
  return response ? (double)webkit_uri_response_get_content_length(response) : 0;
}

static void ao_download_received(WebKitDownload *download, guint64 length, gpointer data) {
  (void)length;
  (void)data;
  uint64_t id = (uint64_t)GPOINTER_TO_SIZE(g_object_get_data(G_OBJECT(download), AO_DOWNLOAD_KEY));
  aoWebKitDownloadProgress(id, (double)webkit_download_get_received_data_length(download),
                           ao_download_total(download), AO_DL_IN_PROGRESS, NULL, NULL);
}

// WebKit emits "finished" after "failed" as well, so a failed download is
// marked and its "finished" is not reported as a completion.
#define AO_DOWNLOAD_FAILED_KEY "ao-download-failed"

static void ao_download_finished(WebKitDownload *download, gpointer data) {
  (void)data;
  if (g_object_get_data(G_OBJECT(download), AO_DOWNLOAD_FAILED_KEY) != NULL) {
    return;
  }
  uint64_t id = (uint64_t)GPOINTER_TO_SIZE(g_object_get_data(G_OBJECT(download), AO_DOWNLOAD_KEY));
  const char *destination = webkit_download_get_destination(download);
  aoWebKitDownloadProgress(id, (double)webkit_download_get_received_data_length(download),
                           ao_download_total(download), AO_DL_COMPLETED,
                           destination ? g_strdup(destination) : NULL, NULL);
}

static void ao_download_failed(WebKitDownload *download, GError *error, gpointer data) {
  (void)data;
  g_object_set_data(G_OBJECT(download), AO_DOWNLOAD_FAILED_KEY, GINT_TO_POINTER(1));
  uint64_t id = (uint64_t)GPOINTER_TO_SIZE(g_object_get_data(G_OBJECT(download), AO_DOWNLOAD_KEY));
  int state = g_error_matches(error, WEBKIT_DOWNLOAD_ERROR, WEBKIT_DOWNLOAD_ERROR_CANCELLED_BY_USER)
                  ? AO_DL_CANCELED
                  : AO_DL_FAILED;
  aoWebKitDownloadProgress(id, (double)webkit_download_get_received_data_length(download),
                           ao_download_total(download), state, NULL,
                           error && error->message ? g_strdup(error->message) : NULL);
}

int ao_wk_download_decide(void *download, const char *path) {
  if (g_object_get_data(G_OBJECT(download), AO_DOWNLOAD_FAILED_KEY) != NULL) {
    return 0;
  }
  if (path != NULL) {
    webkit_download_set_destination(WEBKIT_DOWNLOAD(download), path);
  } else {
    webkit_download_cancel(WEBKIT_DOWNLOAD(download));
  }
  return 1;
}

static void ao_session_download_started(WebKitNetworkSession *session,
                                        WebKitDownload *download, gpointer data) {
  (void)data;
  uint64_t id = ++ao_download_seq;
  g_object_set_data(G_OBJECT(download), AO_DOWNLOAD_KEY, GSIZE_TO_POINTER((gsize)id));
  // WebKitGTK 6.0 has no download -> session accessor, so the session the
  // destination callback needs travels on the download itself.
  g_object_set_data(G_OBJECT(download), AO_SESSION_KEY, session);
  g_atomic_int_inc(&ao_downloads_started);
  g_object_weak_ref(G_OBJECT(download), ao_download_gone, NULL);
  g_signal_connect(download, "decide-destination", G_CALLBACK(ao_download_destination), NULL);
  g_signal_connect(download, "received-data", G_CALLBACK(ao_download_received), NULL);
  g_signal_connect(download, "finished", G_CALLBACK(ao_download_finished), NULL);
  g_signal_connect(download, "failed", G_CALLBACK(ao_download_failed), NULL);
}

void ao_wk_download_cancel(void *download) {
  if (download != NULL) {
    webkit_download_cancel(WEBKIT_DOWNLOAD(download));
  }
}

void ao_wk_download_unref(void *download) {
  if (download != NULL) {
    g_object_unref(G_OBJECT(download));
  }
}

// ---------------------------------------------------------------------------
// Session
// ---------------------------------------------------------------------------

void *ao_wk_session_new(const char *data_dir, const char *cache_dir,
                        const char *cookie_file, int ephemeral, uint64_t profile_id) {
  WebKitNetworkSession *session =
      ephemeral ? webkit_network_session_new_ephemeral()
                : webkit_network_session_new(data_dir, cache_dir);
  if (session == NULL) {
    return NULL;
  }
  g_object_set_data(G_OBJECT(session), AO_PROFILE_KEY, GSIZE_TO_POINTER((gsize)profile_id));
  if (!ephemeral && cookie_file != NULL) {
    webkit_cookie_manager_set_persistent_storage(
        webkit_network_session_get_cookie_manager(session), cookie_file,
        WEBKIT_COOKIE_PERSISTENT_STORAGE_SQLITE);
  }
  g_signal_connect(session, "download-started", G_CALLBACK(ao_session_download_started), NULL);
  return session;
}

void ao_wk_session_free(void *session) {
  if (session != NULL) {
    g_object_unref(G_OBJECT(session));
  }
}

// ---------------------------------------------------------------------------
// View delegates
// ---------------------------------------------------------------------------

static gboolean ao_decide_policy(WebKitWebView *view, WebKitPolicyDecision *decision,
                                 WebKitPolicyDecisionType type, gpointer data) {
  (void)data;
  if (type != WEBKIT_POLICY_DECISION_TYPE_NAVIGATION_ACTION &&
      type != WEBKIT_POLICY_DECISION_TYPE_NEW_WINDOW_ACTION) {
    return FALSE;
  }
  WebKitNavigationPolicyDecision *nav = WEBKIT_NAVIGATION_POLICY_DECISION(decision);
  WebKitNavigationAction *action = webkit_navigation_policy_decision_get_navigation_action(nav);
  WebKitURIRequest *request = action ? webkit_navigation_action_get_request(action) : NULL;
  const char *uri = request ? webkit_uri_request_get_uri(request) : NULL;
  if (uri == NULL) {
    webkit_policy_decision_ignore(decision);
    return TRUE;
  }
  // The decision is DEFERRED, not answered here: navigation authority is the
  // Manager's, and asking it takes Manager locks. Blocking the GTK thread on a
  // Go lock is how the whole UI freezes behind one browser operation, so the
  // decision is held with a reference and finished from a goroutine. A popup
  // the Manager has not adopted has no page id yet; its opener's policy
  // answers for it, so the file policy is the same before and after adoption.
  g_object_ref(decision);
  aoWebKitAllow(ao_view_policy_page_id(view), decision, g_strdup(uri));
  return TRUE;
}

void ao_wk_policy_finish(void *decision, int allow) {
  if (decision == NULL) {
    return;
  }
  if (allow) {
    webkit_policy_decision_use(WEBKIT_POLICY_DECISION(decision));
  } else {
    webkit_policy_decision_ignore(WEBKIT_POLICY_DECISION(decision));
  }
  g_object_unref(G_OBJECT(decision));
}

// ao_wk_free releases memory the C half allocated for the Go half. GLib's
// allocator is not required to be the C library's, so a g_strdup'd string must
// never be handed to free().
void ao_wk_free(void *pointer) { g_free(pointer); }

static void ao_notify_info(GObject *object, GParamSpec *spec, gpointer data) {
  (void)spec;
  (void)data;
  WebKitWebView *view = WEBKIT_WEB_VIEW(object);
  const char *uri = webkit_web_view_get_uri(view);
  const char *title = webkit_web_view_get_title(view);
  aoWebKitPageInfo(ao_view_page_id(view), uri ? g_strdup(uri) : NULL,
                   title ? g_strdup(title) : NULL);
}

// A load commits a new document; a navigation within the same page changes
// the URI without a load (WebKit-6.0.gir, webkit_web_view_get_uri and
// WebKitWebView::load-changed), so COMMITTED is the document signal.
static void ao_load_changed(WebKitWebView *view, WebKitLoadEvent event, gpointer data) {
  (void)data;
  if (event == WEBKIT_LOAD_COMMITTED) {
    aoWebKitDocumentCommitted(ao_view_page_id(view));
  }
  if (event == WEBKIT_LOAD_COMMITTED || event == WEBKIT_LOAD_FINISHED) {
    ao_notify_info(G_OBJECT(view), NULL, NULL);
  }
}

// WebKitWebView:is-loading is the view's own answer, read when it changes
// (WebKit-6.0.gir, webkit_web_view_is_loading).
static void ao_notify_loading(GObject *object, GParamSpec *spec, gpointer data) {
  (void)spec;
  (void)data;
  WebKitWebView *view = WEBKIT_WEB_VIEW(object);
  aoWebKitPageLoading(ao_view_page_id(view), webkit_web_view_is_loading(view) ? 1 : 0);
}

// ao_view_closed and ao_web_process_terminated are connected where each view
// is created (ao_wk_view_new, ao_create_view): a popup can close itself or
// lose its process before the Manager adopts it, and names itself by its
// popup number until then.
static void ao_view_closed(WebKitWebView *view, gpointer data) {
  (void)data;
  aoWebKitPageClosed(ao_view_page_id(view), ao_view_popup_id(view), ao_view_profile_id(view));
}

// WebKitWebView::web-process-terminated (WebKit-6.0.gir): the view's web
// process ended while the view lives on, showing nothing. AO never calls
// webkit_web_view_terminate_web_process, so every reason is reported.
static void ao_web_process_terminated(WebKitWebView *view, WebKitWebProcessTerminationReason reason,
                                      gpointer data) {
  (void)data;
  const char *name = "unknown";
  switch (reason) {
  case WEBKIT_WEB_PROCESS_CRASHED:
    name = "crashed";
    break;
  case WEBKIT_WEB_PROCESS_EXCEEDED_MEMORY_LIMIT:
    name = "exceeded memory limit";
    break;
  case WEBKIT_WEB_PROCESS_TERMINATED_BY_API:
    name = "terminated";
    break;
  }
  aoWebKitPageCrashed(ao_view_page_id(view), ao_view_popup_id(view), ao_view_profile_id(view),
                      name);
}

// ao_script_dialog answers JavaScript dialogs the way the CDP driver does:
// dismissed, except beforeunload which is accepted so a requested navigation
// can continue. A PRESENTED page gets the engine's own dialog instead, because
// a user looking at the page is the one being asked.
static gboolean ao_script_dialog(WebKitWebView *view, WebKitScriptDialog *dialog,
                                 gpointer data) {
  (void)data;
  if (aoWebKitPagePresented(ao_view_page_id(view))) {
    return FALSE;
  }
  switch (webkit_script_dialog_get_dialog_type(dialog)) {
    case WEBKIT_SCRIPT_DIALOG_BEFORE_UNLOAD_CONFIRM:
      webkit_script_dialog_confirm_set_confirmed(dialog, TRUE);
      break;
    case WEBKIT_SCRIPT_DIALOG_CONFIRM:
      webkit_script_dialog_confirm_set_confirmed(dialog, FALSE);
      break;
    case WEBKIT_SCRIPT_DIALOG_PROMPT:
      webkit_script_dialog_prompt_set_text(dialog, "");
      break;
    default:
      break;
  }
  return TRUE;
}

// ao_file_chooser refuses a picker on a hidden agent page — nobody is there to
// answer it — and lets the engine present the real one on a presented page.
static gboolean ao_file_chooser(WebKitWebView *view, WebKitFileChooserRequest *request,
                               gpointer data) {
  (void)data;
  if (aoWebKitPagePresented(ao_view_page_id(view))) {
    return FALSE;
  }
  webkit_file_chooser_request_cancel(request);
  return TRUE;
}

// ao_context_menu suppresses the menu on a hidden agent page and shows the real
// site menu on a presented one.
static gboolean ao_context_menu(WebKitWebView *view, WebKitContextMenu *menu,
                                WebKitHitTestResult *hit, gpointer data) {
  (void)menu;
  (void)hit;
  (void)data;
  return aoWebKitPagePresented(ao_view_page_id(view)) ? FALSE : TRUE;
}

static GtkWidget *ao_create_view(WebKitWebView *view, WebKitNavigationAction *action,
                                 gpointer data) {
  (void)data;
  // "related-view" is construct-only and inherits the opener's network session
  // and web process, which is what makes the popup part of the same workspace
  // profile. Never pass "network-session" alongside it.
  WebKitWebView *popup =
      WEBKIT_WEB_VIEW(g_object_new(WEBKIT_TYPE_WEB_VIEW, "related-view", view, NULL));
  // Hold the popup until the Manager adopts or discards it.
  g_object_ref_sink(popup);
  // The popup starts loading as soon as this returns, before the Manager can
  // adopt it, so every navigation in it is checked from the first one, under
  // its opener's policy until adoption gives it its own.
  g_object_set_data(G_OBJECT(popup), AO_OPENER_KEY,
                    GSIZE_TO_POINTER((gsize)ao_view_policy_page_id(view)));
  g_signal_connect(popup, "decide-policy", G_CALLBACK(ao_decide_policy), NULL);
  // A popup can open its own as its first document parses, before the
  // Manager adopts it: it gets the create handler and the window setting
  // now, and names this view by its popup number until adoption.
  g_signal_connect(popup, "create", G_CALLBACK(ao_create_view), NULL);
  g_signal_connect(popup, "close", G_CALLBACK(ao_view_closed), NULL);
  g_signal_connect(popup, "web-process-terminated", G_CALLBACK(ao_web_process_terminated), NULL);
  WebKitSettings *popup_settings = webkit_web_view_get_settings(popup);
  webkit_settings_set_javascript_can_open_windows_automatically(popup_settings, TRUE);
  webkit_settings_set_enable_fullscreen(popup_settings, FALSE);
  WebKitURIRequest *request = action ? webkit_navigation_action_get_request(action) : NULL;
  const char *uri = request ? webkit_uri_request_get_uri(request) : NULL;
  uint64_t popup_id = aoWebKitPopup(ao_view_page_id(view), ao_view_popup_id(view),
                                    ao_view_profile_id(view), popup, uri ? g_strdup(uri) : NULL);
  // A download the popup starts names it by this (ao_download_destination).
  g_object_set_data(G_OBJECT(popup), AO_POPUP_KEY, GSIZE_TO_POINTER((gsize)popup_id));
  return GTK_WIDGET(popup);
}

static void ao_script_message(WebKitUserContentManager *manager, JSCValue *value,
                              gpointer data) {
  (void)manager;
  uint64_t page_id = (uint64_t)GPOINTER_TO_SIZE(data);
  if (!jsc_value_is_string(value)) {
    return;
  }
  aoWebKitConsole(page_id, jsc_value_to_string(value));
}

// ---------------------------------------------------------------------------
// Accelerators: app chords pressed while the PAGE has keyboard focus.
//
// Once the user clicks into page content the view owns every key, Ctrl+W
// included. A capture-phase key controller on the view offers modifier chords
// to Go first (aoWebKitKeyChord, a synchronous set lookup); a chord AO binds
// is stopped here and dispatched by the SPA, which Go has given keyboard
// focus by then (ao_wk_focus_app); everything else reaches the page.
// A bare Escape is offered too, and always reaches the page: Go only observes
// it. GTK 4 reports no key repeat, so a held Escape is told apart here: it is
// down from its press until its release or the view losing focus.
// The controller sits on the view, so it only ever sees events targeted at
// the page — a chord typed into the SPA never passes through it.

#define AO_ESCAPE_DOWN_KEY "ao-escape-down"

static void ao_escape_up(GtkWidget *view) {
  g_object_set_data(G_OBJECT(view), AO_ESCAPE_DOWN_KEY, NULL);
}

// ao_view_composing reports whether the view's input method has a
// composition in progress (a non-empty preedit). This controller runs in the
// capture phase, before WebKit hands the key to the input method, so an
// Escape that will cancel the composition is still seen with it.
static int ao_view_composing(GtkWidget *view) {
  WebKitInputMethodContext *im = webkit_web_view_get_input_method_context(WEBKIT_WEB_VIEW(view));
  if (im == NULL) {
    return 0;
  }
  char *text = NULL;
  GList *underlines = NULL;
  guint cursor = 0;
  webkit_input_method_context_get_preedit(im, &text, &underlines, &cursor);
  int composing = text != NULL && text[0] != '\0';
  g_free(text);
  g_list_free_full(underlines, (GDestroyNotify)webkit_input_method_underline_free);
  return composing;
}

int ao_wk_view_has_input_method(void *view) {
  return webkit_web_view_get_input_method_context(WEBKIT_WEB_VIEW(view)) != NULL;
}
// ---------------------------------------------------------------------------

// ao_key_name spells a keyval the way KeyboardEvent.key does, which is the
// spelling keybindings are written in. NULL for keys no chord is bound to.
static const char *ao_key_name(guint keyval, char *buf, size_t buf_len) {
  switch (keyval) {
    case GDK_KEY_Return: case GDK_KEY_KP_Enter: return "enter";
    case GDK_KEY_Escape: return "escape";
    case GDK_KEY_Tab: case GDK_KEY_ISO_Left_Tab: return "tab";
    case GDK_KEY_BackSpace: return "backspace";
    case GDK_KEY_Delete: return "delete";
    case GDK_KEY_Insert: return "insert";
    case GDK_KEY_Up: return "arrowup";
    case GDK_KEY_Down: return "arrowdown";
    case GDK_KEY_Left: return "arrowleft";
    case GDK_KEY_Right: return "arrowright";
    case GDK_KEY_Home: return "home";
    case GDK_KEY_End: return "end";
    case GDK_KEY_Page_Up: return "pageup";
    case GDK_KEY_Page_Down: return "pagedown";
    case GDK_KEY_space: return " ";
    default: break;
  }
  if (keyval >= GDK_KEY_F1 && keyval <= GDK_KEY_F12) {
    g_snprintf(buf, buf_len, "f%u", keyval - GDK_KEY_F1 + 1);
    return buf;
  }
  gunichar c = gdk_keyval_to_unicode(keyval);
  if (c < 0x20 || c == 0x7f) {
    return NULL;
  }
  int n = g_unichar_to_utf8(g_unichar_tolower(c), buf);
  buf[n] = '\0';
  return buf;
}

static gboolean ao_key_pressed(GtkEventControllerKey *controller, guint keyval, guint keycode,
                               GdkModifierType state, gpointer data) {
  (void)keycode;
  (void)data;
  int ctrl = (state & GDK_CONTROL_MASK) != 0;
  int meta = (state & (GDK_META_MASK | GDK_SUPER_MASK)) != 0;
  int alt = (state & GDK_ALT_MASK) != 0;
  int shift = (state & GDK_SHIFT_MASK) != 0;
  if (!ctrl && !meta && !alt && keyval != GDK_KEY_Escape) {
    return FALSE;
  }
  char buf[8];
  const char *key = ao_key_name(keyval, buf, sizeof buf);
  if (key == NULL) {
    return FALSE;
  }
  GtkWidget *view = gtk_event_controller_get_widget(GTK_EVENT_CONTROLLER(controller));
  int held = 0;
  int composing = 0;
  if (keyval == GDK_KEY_Escape) {
    held = g_object_get_data(G_OBJECT(view), AO_ESCAPE_DOWN_KEY) != NULL;
    g_object_set_data(G_OBJECT(view), AO_ESCAPE_DOWN_KEY, GINT_TO_POINTER(1));
    composing = ao_view_composing(view);
  }
  return aoWebKitKeyChord(ao_view_page_id(view), key, ctrl, meta, alt, shift, held, composing) == 1;
}

static void ao_key_released(GtkEventControllerKey *controller, guint keyval, guint keycode,
                            GdkModifierType state, gpointer data) {
  (void)keycode;
  (void)state;
  (void)data;
  if (keyval == GDK_KEY_Escape) {
    ao_escape_up(gtk_event_controller_get_widget(GTK_EVENT_CONTROLLER(controller)));
  }
}

static void ao_focus_left(GtkEventControllerFocus *controller, gpointer data) {
  (void)data;
  ao_escape_up(gtk_event_controller_get_widget(GTK_EVENT_CONTROLLER(controller)));
}

int ao_wk_view_offer_ctrl_key(void *view, unsigned int unicode) {
  GtkEventController *keys = g_object_get_data(G_OBJECT(view), "ao-key-controller");
  if (keys == NULL) {
    return -1;
  }
  gboolean handled = FALSE;
  g_signal_emit_by_name(keys, "key-pressed", gdk_unicode_to_keyval(unicode), 0u, GDK_CONTROL_MASK,
                        &handled);
  return handled ? 1 : 0;
}

void ao_wk_view_terminate_web_process(void *view) {
  webkit_web_view_terminate_web_process(WEBKIT_WEB_VIEW(view));
}

int ao_wk_view_offer_escape(void *view, int ctrl, int release) {
  GtkEventController *keys = g_object_get_data(G_OBJECT(view), "ao-key-controller");
  if (keys == NULL) {
    return -1;
  }
  GdkModifierType state = ctrl ? GDK_CONTROL_MASK : 0;
  gboolean handled = FALSE;
  g_signal_emit_by_name(keys, "key-pressed", (guint)GDK_KEY_Escape, 0u, state, &handled);
  if (release) {
    g_signal_emit_by_name(keys, "key-released", (guint)GDK_KEY_Escape, 0u, state);
  }
  return handled ? 1 : 0;
}

// ---------------------------------------------------------------------------
// Find: WebKitFindController (WebKitFindController.h). search, search_next and
// search_previous each answer once, asynchronously, with found-text or
// failed-to-find-text (WebKit-6.0.gir). The controller keeps the call ids in
// issue order, so each answer goes to the call that caused it, and an answer
// for a call whose caller gave up completes nothing.
// ---------------------------------------------------------------------------

static void ao_find_answer(WebKitFindController *finder, int found, guint match_count) {
  GQueue *calls = g_object_get_data(G_OBJECT(finder), AO_FIND_CALLS_KEY);
  if (calls == NULL || g_queue_is_empty(calls)) {
    return;
  }
  uint64_t call_id = (uint64_t)GPOINTER_TO_SIZE(g_queue_pop_head(calls));
  aoWebKitFindDone(call_id, found, match_count);
}

static void ao_found_text(WebKitFindController *finder, guint match_count, gpointer data) {
  ao_find_answer(finder, 1, match_count);
}

static void ao_failed_to_find_text(WebKitFindController *finder, gpointer data) {
  ao_find_answer(finder, 0, 0);
}

static void ao_connect_find(WebKitWebView *view) {
  WebKitFindController *finder = webkit_web_view_get_find_controller(view);
  if (finder == NULL || g_object_get_data(G_OBJECT(finder), AO_FIND_CALLS_KEY) != NULL) {
    return;
  }
  g_object_set_data_full(G_OBJECT(finder), AO_FIND_CALLS_KEY, g_queue_new(),
                         (GDestroyNotify)g_queue_free);
  g_signal_connect(finder, "found-text", G_CALLBACK(ao_found_text), NULL);
  g_signal_connect(finder, "failed-to-find-text", G_CALLBACK(ao_failed_to_find_text), NULL);
}

void ao_wk_view_find(void *view, int op, const char *text, unsigned int max_match_count,
                     uint64_t call_id) {
  WebKitFindController *finder = webkit_web_view_get_find_controller(WEBKIT_WEB_VIEW(view));
  GQueue *calls = finder ? g_object_get_data(G_OBJECT(finder), AO_FIND_CALLS_KEY) : NULL;
  if (calls == NULL) {
    aoWebKitFindDone(call_id, -1, 0);
    return;
  }
  g_queue_push_tail(calls, GSIZE_TO_POINTER((gsize)call_id));
  switch (op) {
    case AO_FIND_SEARCH:
      webkit_find_controller_search(
          finder, text, WEBKIT_FIND_OPTIONS_CASE_INSENSITIVE | WEBKIT_FIND_OPTIONS_WRAP_AROUND,
          max_match_count);
      break;
    case AO_FIND_NEXT:
      webkit_find_controller_search_next(finder);
      break;
    default:
      webkit_find_controller_search_previous(finder);
      break;
  }
}

void ao_wk_view_find_finish(void *view) {
  WebKitFindController *finder = webkit_web_view_get_find_controller(WEBKIT_WEB_VIEW(view));
  if (finder != NULL) {
    webkit_find_controller_search_finish(finder);
  }
}

// The find's frame script (webkitFindFrameScript), set once with the host;
// every view gets it in the find's isolated world.
static char *ao_find_frame_script = NULL;
static char *ao_find_world = NULL;

void ao_wk_set_find_frame_script(const char *script, const char *world) {
  if (ao_find_frame_script == NULL) {
    ao_find_frame_script = g_strdup(script);
    ao_find_world = g_strdup(world);
  }
}

static void ao_connect_view(WebKitWebView *view, uint64_t page_id, const char *user_script,
                            const char *console_handler) {
  g_object_set_data(G_OBJECT(view), AO_PAGE_KEY, GSIZE_TO_POINTER((gsize)page_id));
  GtkEventController *keys = gtk_event_controller_key_new();
  gtk_event_controller_set_propagation_phase(keys, GTK_PHASE_CAPTURE);
  g_signal_connect(keys, "key-pressed", G_CALLBACK(ao_key_pressed), NULL);
  g_signal_connect(keys, "key-released", G_CALLBACK(ao_key_released), NULL);
  gtk_widget_add_controller(GTK_WIDGET(view), keys);
  g_object_set_data(G_OBJECT(view), "ao-key-controller", keys);
  GtkEventController *focus = gtk_event_controller_focus_new();
  g_signal_connect(focus, "leave", G_CALLBACK(ao_focus_left), NULL);
  gtk_widget_add_controller(GTK_WIDGET(view), focus);
  WebKitSettings *settings = webkit_web_view_get_settings(view);
  webkit_settings_set_enable_developer_extras(settings, TRUE);
  webkit_settings_set_javascript_can_open_windows_automatically(settings, TRUE);
  // Keep media confined to the browser pane rather than letting WebKitGTK
  // fullscreen the host GtkWindow outside AO's pane chrome.
  webkit_settings_set_enable_fullscreen(settings, FALSE);

  WebKitUserContentManager *ucm = webkit_web_view_get_user_content_manager(view);
  if (ucm != NULL && user_script != NULL && console_handler != NULL) {
    webkit_user_content_manager_register_script_message_handler(ucm, console_handler, NULL);
    char *signal = g_strdup_printf("script-message-received::%s", console_handler);
    g_signal_connect(ucm, signal, G_CALLBACK(ao_script_message),
                     GSIZE_TO_POINTER((gsize)page_id));
    g_free(signal);
    WebKitUserScript *script = webkit_user_script_new(
        user_script, WEBKIT_USER_CONTENT_INJECT_ALL_FRAMES,
        WEBKIT_USER_SCRIPT_INJECT_AT_DOCUMENT_START, NULL, NULL);
    webkit_user_content_manager_add_script(ucm, script);
    webkit_user_script_unref(script);
    // A popup shares its opener's content manager (related-view), which
    // already carries the frame script.
    if (ao_find_frame_script != NULL && g_object_get_data(G_OBJECT(ucm), "ao-find-frames") == NULL) {
      g_object_set_data(G_OBJECT(ucm), "ao-find-frames", GINT_TO_POINTER(1));
      WebKitUserScript *frames = webkit_user_script_new_for_world(
          ao_find_frame_script, WEBKIT_USER_CONTENT_INJECT_ALL_FRAMES,
          WEBKIT_USER_SCRIPT_INJECT_AT_DOCUMENT_START, ao_find_world, NULL, NULL);
      webkit_user_content_manager_add_script(ucm, frames);
      webkit_user_script_unref(frames);
    }
  }

  g_signal_connect(view, "notify::title", G_CALLBACK(ao_notify_info), NULL);
  g_signal_connect(view, "notify::uri", G_CALLBACK(ao_notify_info), NULL);
  g_signal_connect(view, "load-changed", G_CALLBACK(ao_load_changed), NULL);
  g_signal_connect(view, "notify::is-loading", G_CALLBACK(ao_notify_loading), NULL);
  g_signal_connect(view, "script-dialog", G_CALLBACK(ao_script_dialog), NULL);
  g_signal_connect(view, "run-file-chooser", G_CALLBACK(ao_file_chooser), NULL);
  g_signal_connect(view, "context-menu", G_CALLBACK(ao_context_menu), NULL);
  ao_connect_find(view);
}

void *ao_wk_view_new(void *session, uint64_t page_id, const char *user_script,
                     const char *console_handler) {
  WebKitUserContentManager *ucm = webkit_user_content_manager_new();
  WebKitWebView *view = WEBKIT_WEB_VIEW(g_object_new(
      WEBKIT_TYPE_WEB_VIEW, "network-session", WEBKIT_NETWORK_SESSION(session),
      "user-content-manager", ucm, NULL));
  g_object_unref(ucm);
  if (view == NULL) {
    return NULL;
  }
  g_object_ref_sink(view);
  // The policy, create, close and termination handlers are connected where
  // each view is created, never in ao_connect_view: a popup needs them
  // before adoption (ao_create_view).
  g_signal_connect(view, "decide-policy", G_CALLBACK(ao_decide_policy), NULL);
  g_signal_connect(view, "create", G_CALLBACK(ao_create_view), NULL);
  g_signal_connect(view, "close", G_CALLBACK(ao_view_closed), NULL);
  g_signal_connect(view, "web-process-terminated", G_CALLBACK(ao_web_process_terminated), NULL);
  ao_connect_view(view, page_id, user_script, console_handler);
  return view;
}

void ao_wk_view_adopt(void *view, uint64_t page_id, const char *user_script,
                      const char *console_handler) {
  ao_connect_view(WEBKIT_WEB_VIEW(view), page_id, user_script, console_handler);
  // The popup's address and title changed unobserved until now: report them
  // as they are, so its tab starts from them.
  ao_notify_info(G_OBJECT(view), NULL, NULL);
}

int ao_wk_view_close(void *view) {
  if (view == NULL) {
    return 0;
  }
  GtkWidget *w = GTK_WIDGET(view);
  int held = ao_view_holds_focus(w);
  // The host leaves the tree and is dropped first; its dispose unparents the
  // view, which the engine's own reference keeps alive for the close.
  ao_host_forget(w);
  g_signal_handlers_disconnect_by_func(view, G_CALLBACK(ao_view_closed), NULL);
  g_signal_handlers_disconnect_by_func(view, G_CALLBACK(ao_web_process_terminated), NULL);
  webkit_web_view_try_close(WEBKIT_WEB_VIEW(view));
  g_object_unref(G_OBJECT(view));
  return ao_release_focus(held);
}

// ao_wk_view_set_background paints the page's base color (the Manager's
// pageBase) — what shows wherever the document leaves its background
// transparent or has not painted yet, including a strip a clip rect just
// exposed. Always opaque: a translucent view would show the SPA through the
// page.
void ao_wk_view_set_background(void *view, double red, double green, double blue) {
  GdkRGBA color = {(float)red, (float)green, (float)blue, 1.0f};
  webkit_web_view_set_background_color(WEBKIT_WEB_VIEW(view), &color);
}

// ao_wk_view_set_size is the page's viewport: the exact allocation its host
// gives it, parked or presented. Never a size request, which cannot shrink a
// WebKitWebView.
void ao_wk_view_set_size(void *view, int width, int height) {
  AoViewHost *host = ao_host_for(GTK_WIDGET(view));
  if (width > 0 && height > 0) {
    host->page_w = width;
    host->page_h = height;
  }
  gtk_widget_queue_allocate(GTK_WIDGET(host));
}

void ao_wk_view_open_inspector(void *view) {
  WebKitWebInspector *inspector =
      webkit_web_view_get_inspector(WEBKIT_WEB_VIEW(view));
  if (inspector != NULL) {
    webkit_web_inspector_show(inspector);
  }
}

void ao_wk_view_load_uri(void *view, const char *uri) {
  webkit_web_view_load_uri(WEBKIT_WEB_VIEW(view), uri);
}

// action: 0 back, 1 forward, 2 reload, 3 stop.
void ao_wk_view_history(void *view, int action) {
  WebKitWebView *v = WEBKIT_WEB_VIEW(view);
  switch (action) {
    case 0:
      webkit_web_view_go_back(v);
      break;
    case 1:
      webkit_web_view_go_forward(v);
      break;
    case 2:
      webkit_web_view_reload(v);
      break;
    default:
      webkit_web_view_stop_loading(v);
      break;
  }
}

int ao_wk_view_is_loading(void *view) {
  return webkit_web_view_is_loading(WEBKIT_WEB_VIEW(view)) ? 1 : 0;
}

int ao_wk_view_can_go(void *view, int forward) {
  WebKitWebView *v = WEBKIT_WEB_VIEW(view);
  return (forward ? webkit_web_view_can_go_forward(v) : webkit_web_view_can_go_back(v)) ? 1 : 0;
}

// ---------------------------------------------------------------------------
// Evaluation
// ---------------------------------------------------------------------------

static void ao_eval_finished(GObject *object, GAsyncResult *result, gpointer data) {
  uint64_t call_id = (uint64_t)GPOINTER_TO_SIZE(data);
  GError *error = NULL;
  JSCValue *value = webkit_web_view_call_async_javascript_function_finish(
      WEBKIT_WEB_VIEW(object), result, &error);
  if (error != NULL) {
    char *message = g_strdup(error->message ? error->message : "evaluation failed");
    g_error_free(error);
    aoWebKitEvalDone(call_id, NULL, message);
    return;
  }
  if (value == NULL || jsc_value_is_undefined(value)) {
    // An absent result, the same thing CDP reports for a void expression.
    if (value != NULL) {
      g_object_unref(value);
    }
    aoWebKitEvalDone(call_id, NULL, NULL);
    return;
  }
  // jsc_value_to_json is JSON.stringify in the value's context. It answers
  // NULL for a value with no JSON text, such as a function, and for one it
  // throws on, such as a cycle. That is an error, not an absent result, and
  // the throw is cleared so it does not stay pending on the page's context.
  char *json = jsc_value_to_json(value, 0);
  if (json == NULL) {
    jsc_context_clear_exception(jsc_value_get_context(value));
    g_object_unref(value);
    aoWebKitEvalDone(call_id, NULL, g_strdup("browser: result is not JSON-encodable"));
    return;
  }
  g_object_unref(value);
  aoWebKitEvalDone(call_id, json, NULL);
}

void ao_wk_view_eval(void *view, const char *body, const char *world, uint64_t call_id) {
  webkit_web_view_call_async_javascript_function(
      WEBKIT_WEB_VIEW(view), body, -1, NULL, world, NULL, NULL, ao_eval_finished,
      GSIZE_TO_POINTER((gsize)call_id));
}

// ---------------------------------------------------------------------------
// Snapshot
// ---------------------------------------------------------------------------

static void ao_snapshot_finished(GObject *object, GAsyncResult *result, gpointer data) {
  uint64_t call_id = (uint64_t)GPOINTER_TO_SIZE(data);
  GError *error = NULL;
  GdkTexture *texture =
      webkit_web_view_get_snapshot_finish(WEBKIT_WEB_VIEW(object), result, &error);
  if (error != NULL || texture == NULL) {
    char *message = g_strdup(error && error->message ? error->message : "snapshot failed");
    if (error != NULL) {
      g_error_free(error);
    }
    aoWebKitSnapshotDone(call_id, NULL, 0, 0, 0, message);
    return;
  }
  int width = gdk_texture_get_width(texture);
  int height = gdk_texture_get_height(texture);
  gsize stride = (gsize)width * 4;
  guchar *pixels = g_malloc0(stride * (gsize)height);
  gdk_texture_download(texture, pixels, stride);
  g_object_unref(texture);
  aoWebKitSnapshotDone(call_id, pixels, width, height, (int)stride, NULL);
}

void ao_wk_view_snapshot(void *view, int full_document, uint64_t call_id) {
  webkit_web_view_get_snapshot(
      WEBKIT_WEB_VIEW(view),
      full_document ? WEBKIT_SNAPSHOT_REGION_FULL_DOCUMENT : WEBKIT_SNAPSHOT_REGION_VISIBLE,
      WEBKIT_SNAPSHOT_OPTIONS_NONE, NULL, ao_snapshot_finished,
      GSIZE_TO_POINTER((gsize)call_id));
}
