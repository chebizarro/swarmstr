#include "../src/app/surfaces/memory-sync.h"
#include <adwaita.h>

#define METHOD(name) METIQ_DESKTOP_METHOD_memory_sync_ ## name

typedef struct { GtkWidget *page; AppController *controller; gboolean mismatch; guint confirms; } Fixture;
static void changed(AppController *app, AppChange change, const char *notice G_GNUC_UNUSED, gpointer data)
{
    Fixture *f = data;
    if (change == APP_MEMORY_SYNC_PAIRING) memory_sync_event(f->page, app);
}
static void push(Fixture *f, guint64 generation, const char *id, const char *state, const char *key, const char *value)
{
    g_autoptr(json_t) event = json_pack("{s:s,s:{s:s,s:s,s:s,s:s}}", "event", "memory.sync.pairing", "payload",
        "id", id, "kind", "pair", "state", state, key, value);
    app_controller_event(f->controller, generation, event);
}
static void peer(gpointer data, guint64 generation, const char *method, json_t *params,
                 GCancellable *cancel G_GNUC_UNUSED, AppReply reply, gpointer request)
{
    Fixture *f = data;
    g_autoptr(json_t) payload = NULL;
    if (!strcmp(method, METHOD(status)))
        payload = json_pack("{s:s,s:b,s:b}", "keyHolder", "local", "enabled", 1, "canDerive", 1);
    else if (!strcmp(method, METHOD(pair_start))) {
        push(f, generation + 1, "ours", "compare", "code", "999999");
        push(f, generation, "other", "compare", "code", "777777");
        push(f, generation, "ours", "compare", "code", "001234");
        payload = json_pack("{s:s,s:s}", "pairingId", "ours", "uri", "nostrpair://example");
    } else if (!strcmp(method, METHOD(pair_confirm))) {
        f->confirms++;
        g_assert_cmpstr(app_string(params, "pairingId"), ==, "ours");
        g_assert_cmpint(json_is_true(json_object_get(params, "matches")), ==, !f->mismatch);
        g_assert_cmpstr(app_string(params, "passphrase"), ==, f->mismatch ? "" : "fixture-secret");
        if (f->mismatch) push(f, generation, "ours", "failed", "reason", "codes_do_not_match");
        else push(f, generation, "ours", "transferring", "reason", "");
        payload = json_pack("{s:s}", "state", f->mismatch ? "failed" : "transferring");
    } else if (!strcmp(method, METHOD(devices_list)))
        payload = json_pack("{s:[]}", "devices");
    else payload = json_object();
    g_autoptr(json_t) response = json_pack("{s:b,s:O}", "ok", 1, "payload", payload);
    reply(response, NULL, request);
}
static GtkWidget *find(GtkWidget *root, GType type, const char *label)
{
    if (G_TYPE_CHECK_INSTANCE_TYPE(root, type)) {
        const char *actual = GTK_IS_LABEL(root) ? gtk_label_get_text(GTK_LABEL(root)) :
            GTK_IS_BUTTON(root) ? gtk_button_get_label(GTK_BUTTON(root)) : NULL;
        if (!label || !g_strcmp0(label, actual)) return root;
    }
    for (GtkWidget *w = gtk_widget_get_first_child(root); w; w = gtk_widget_get_next_sibling(w)) {
        GtkWidget *result = find(w, type, label);
        if (result) return result;
    }
    return NULL;
}
static void pairing(gconstpointer mode)
{
    guint flags = GPOINTER_TO_UINT(mode);
    Fixture f = {.mismatch = (flags & 1) != 0};
    f.page = g_object_ref_sink(memory_sync_page());
    f.controller = app_controller_new_fake(peer, &f, changed, &f);
    g_autoptr(json_t) names = json_array(), descriptors = json_array();
    for (guint i = 0; i < G_N_ELEMENTS(metiq_desktop_methods); i++) {
        const char *name = metiq_desktop_methods[i].name;
        if (g_str_has_prefix(name, "memory.sync.") && !((flags & 2) && !strcmp(name, METHOD(status)))) {
            json_array_append_new(names, json_string(name));
            json_array_append_new(descriptors, json_pack("{s:s,s:s}", "name", name, "scope", metiq_desktop_methods[i].scope));
        }
    }
    g_autoptr(json_t) hello = json_pack("{s:{s:s,s:[s]},s:{s:O,s:O,s:[s]}}",
        "auth", "role", "operator", "scopes", "operator.admin", "features", "methods", names,
        "methodDescriptors", descriptors, "events", "memory.sync.pairing");
    app_controller_fake_ready(f.controller, 7, hello);
    memory_sync_bind(f.page, f.controller, TRUE);
    GtkWidget *start = find(f.page, GTK_TYPE_BUTTON, "Show _Key Copy QR Code");
    g_assert_nonnull(start);
    g_assert_true(gtk_widget_get_visible(start));
    GtkWidget *match = find(f.page, GTK_TYPE_BUTTON, "Codes _Match");
    GtkWidget *yes = find(f.page, GTK_TYPE_BUTTON, "_Confirm Key Copy");
    GtkWidget *no = find(f.page, GTK_TYPE_BUTTON, "Codes Do _Not Match");
    GtkWidget *pass = find(gtk_widget_get_parent(gtk_widget_get_parent(yes)), GTK_TYPE_PASSWORD_ENTRY, NULL);
    g_assert_nonnull(pass);
    g_signal_emit_by_name(yes, "clicked");
    g_assert_cmpuint(f.confirms, ==, 0);
    g_signal_emit_by_name(start, "clicked");
    g_assert_nonnull(gtk_picture_get_paintable(GTK_PICTURE(find(f.page, GTK_TYPE_PICTURE, NULL))));
    g_assert_nonnull(find(f.page, GTK_TYPE_LABEL, "001234"));
    g_assert_null(find(f.page, GTK_TYPE_LABEL, "999999"));
    g_assert_null(find(f.page, GTK_TYPE_LABEL, "777777"));
    g_assert_cmpuint(f.confirms, ==, 0);
    g_assert_false(gtk_widget_get_visible(pass));
    if (!f.mismatch) {
        g_signal_emit_by_name(match, "clicked");
        g_assert_true(gtk_widget_get_visible(pass));
        g_assert_cmpuint(f.confirms, ==, 0);
    }
    gtk_editable_set_text(GTK_EDITABLE(pass), "fixture-secret");
    g_signal_emit_by_name(f.mismatch ? no : yes, "clicked");
    g_assert_cmpuint(f.confirms, ==, 1);
    g_assert_cmpstr(gtk_editable_get_text(GTK_EDITABLE(pass)), ==, "");
    g_assert_nonnull(find(f.page, GTK_TYPE_LABEL, f.mismatch ? "The codes did not match. The copy ended." : "Copying the key…"));
    g_assert_null(find(f.page, GTK_TYPE_LABEL, "fixture-secret"));
    memory_sync_bind(f.page, NULL, FALSE);
    g_object_unref(f.page);
    app_controller_quit(f.controller);
    app_controller_free(f.controller);
}
int main(int argc, char **argv)
{
    g_test_init(&argc, &argv, NULL);
    if (!gtk_init_check()) return 77;
    adw_init();
    g_test_add_data_func("/sync/MemoryPairingShowsCodeBeforeTransfer", GINT_TO_POINTER(0), pairing);
    g_test_add_data_func("/sync/MemoryPairingAbortsOnMismatch", GINT_TO_POINTER(1), pairing);
    g_test_add_data_func("/sync/MemoryPairingBeforeReplicationStatus", GUINT_TO_POINTER(2), pairing);
    return g_test_run();
}
