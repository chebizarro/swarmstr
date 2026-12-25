#include "voice.h"
#include "voice-media.h"
#include "../audio.h"
#include "../trust.h"
#include "../controller.h"
#include <glib-unix.h>
#include <string.h>

#define AUDIO "talk.session.audio"
#define CLOSED "talk.session.closed"
#define TRANSCRIPT "talk.session.transcript"

typedef struct {
    GtkWindow *window;
    GApplication *app;
    GtkWidget *status, *turn, *interrupt, *connect, *mode, *privacy;
    TalkFormat input, output;
    TalkVAD vad;
    double sensitivity;
    gint64 playing_until;
    gboolean monitoring, global_held;
    MetiqClient *client;
    MetiqSubscription *events;
    TalkAudio *device;
    char *id;
    guint audio_watch;
    GSource *playback_deadline;
    TalkChunks chunks;
    gboolean pending, recording, pressed, suppress;
} Voice;

static void cancel_deadline(Voice *v)
{
    if (v->playback_deadline) g_source_destroy(v->playback_deadline);
    g_clear_pointer(&v->playback_deadline, g_source_unref);
}

static void stop(Voice *v, const char *message)
{
    cancel_deadline(v);
    v->monitoring = v->global_held = FALSE;
    v->playing_until = 0;
    v->vad = (TalkVAD){0};
    g_clear_handle_id(&v->audio_watch, g_source_remove);
    g_clear_pointer(&v->device, talk_audio_close);
    talk_chunks_clear(&v->chunks);
    g_clear_pointer(&v->id, g_free);
    if (v->events) g_signal_handlers_disconnect_by_data(v->events, v);
    g_clear_object(&v->events);
    v->recording = v->pending = v->pressed = v->suppress = FALSE;
    if (message) {
        gtk_widget_set_sensitive(v->turn, FALSE);
        gtk_widget_set_sensitive(v->interrupt, FALSE);
        gtk_widget_set_sensitive(v->connect, talk_audio_available());
        gtk_button_set_label(GTK_BUTTON(v->turn), "Start Turn");
        gtk_label_set_text(GTK_LABEL(v->status), message);
    }
}

static void disconnect(Voice *v, const char *message)
{
    g_signal_handlers_block_matched(v->client, G_SIGNAL_MATCH_DATA, 0, 0, NULL, NULL, v);
    metiq_client_close(v->client);
    g_signal_handlers_unblock_matched(v->client, G_SIGNAL_MATCH_DATA, 0, 0, NULL, NULL, v);
    stop(v, message);
}

static void free_voice(gpointer data)
{
    Voice *v = data;
    g_signal_handlers_disconnect_by_data(v->client, v);
    disconnect(v, NULL);
    g_object_unref(v->client);
    g_free(v);
}

typedef struct { GtkWindow *window; guint64 generation; } Request;
static Request *request(Voice *v)
{
    Request *r = g_new(Request, 1);
    *r = (Request){g_object_ref(v->window), metiq_client_generation(v->client)};
    return r;
}
static void request_free(Request *r) { g_object_unref(r->window); g_free(r); }
G_DEFINE_AUTOPTR_CLEANUP_FUNC(Request, request_free)
static Voice *current(Request *r, MetiqClient *c)
{
    Voice *v = g_object_get_data(G_OBJECT(r->window), "talk");
    return v && v->client == c && gtk_widget_get_visible(GTK_WIDGET(v->window)) &&
        metiq_client_is_current(c, r->generation) ? v : NULL;
}
static json_t *payload(json_t *reply)
{
    return json_is_true(json_object_get(reply, "ok")) ? json_object_get(reply, "payload") : NULL;
}
static void rpc(Voice *v, const char *method, json_t *params, GAsyncReadyCallback callback)
{
    metiq_client_call_async(v->client, metiq_client_generation(v->client), method, params, NULL, callback, request(v));
}
static void session_rpc(Voice *v, const char *method, GAsyncReadyCallback callback)
{
    g_autoptr(json_t) params = json_pack("{s:s}", "session_id", v->id);
    rpc(v, method, params, callback);
}

static gboolean parse_format(json_t *obj, TalkFormat *format, gboolean allow_none)
{
    const char *encoding = app_string(obj, "encoding");
    if (allow_none && !g_strcmp0(encoding, "none")) return TRUE;
    json_int_t rate = json_integer_value(json_object_get(obj, "sampleRateHz"));
    json_int_t channels = json_integer_value(json_object_get(obj, "channels"));
    if (g_strcmp0(encoding, "pcm16") || rate < 8000 || rate > 96000 || channels < 1 || channels > 2) return FALSE;
    *format = (TalkFormat){rate, channels};
    return TRUE;
}

static void monitor_start(Voice *v, gsize bytes);
static void receive(MetiqSubscription *sub, Voice *v)
{
    g_autoptr(MetiqSubscription) keep = g_object_ref(sub);
    json_t *frame;
    while ((frame = metiq_subscription_pop(sub))) {
        g_autoptr(json_t) item = frame;
        json_t *p = json_object_get(item, "payload");
        if (!v->id || g_strcmp0(app_string(p, "sessionId"), v->id)) continue;
        const char *event = app_string(item, "event");
        if (!g_strcmp0(event, CLOSED)) {
            disconnect(v, "Talk ended. Start talk to reconnect.");
            return;
        }
        if (!g_strcmp0(event, TRANSCRIPT))
            gtk_label_set_text(GTK_LABEL(v->status), app_string(p, "text"));
        if (!g_strcmp0(event, AUDIO) && !v->recording && !v->suppress) {
            const char *encoded = app_string(p, "audioBase64");
            gsize count = 0;
            g_autofree guchar *data = encoded ? g_base64_decode(encoded, &count) : NULL;
            if (!count || g_strcmp0(app_string(p, "format"), "pcm16") || !talk_audio_play(v->device, data, count)) {
                disconnect(v, "Talk playback stopped.");
                return;
            }
            monitor_start(v, count);
        }
    }
}

static void set_turn(Voice *, gboolean);
static void capture_next(Voice *v);
static void interrupt(Voice *v);
static void monitor_stop(Voice *v)
{
    if (!v->monitoring) return;
    cancel_deadline(v);
    v->monitoring = FALSE;
    talk_audio_record(v->device, FALSE);
    g_clear_handle_id(&v->audio_watch, g_source_remove);
    v->vad = (TalkVAD){0};
    v->playing_until = 0;
}
static gboolean audio_ready(gint fd G_GNUC_UNUSED, GIOCondition condition G_GNUC_UNUSED, gpointer data)
{
    Voice *v = data;
    if (v->monitoring) {
        if (g_get_monotonic_time() >= v->playing_until) {
            monitor_stop(v);
            return G_SOURCE_REMOVE;
        }
        g_autoptr(GBytes) audio = talk_audio_pull(v->device);
        gsize size = 0;
        const guint8 *pcm = audio ? g_bytes_get_data(audio, &size) : NULL;
        if (pcm && talk_detect_barge_in(&v->vad, pcm, size, v->input.rate, v->input.channels, v->sensitivity, v->suppress)) {
            if (v->pending) return G_SOURCE_CONTINUE;
            interrupt(v);
            return G_SOURCE_REMOVE;
        }
        return G_SOURCE_CONTINUE;
    }
    v->audio_watch = 0;
    capture_next(v);
    return G_SOURCE_REMOVE;
}
static gboolean playback_ended(gpointer data)
{
    monitor_stop(data);
    return G_SOURCE_REMOVE;
}

static void monitor_start(Voice *v, gsize bytes)
{
    if (!v->output.rate || !v->output.channels) return;
    v->playing_until = MAX(g_get_monotonic_time(), v->playing_until) +
                       (gint64)bytes * G_USEC_PER_SEC / (v->output.rate * v->output.channels * 2);
    if (!v->monitoring) {
        v->monitoring = TRUE;
        v->vad = (TalkVAD){0};
        talk_audio_record(v->device, TRUE);
        v->audio_watch = g_unix_fd_add(talk_audio_fd(v->device), G_IO_IN, audio_ready, v);
        v->playback_deadline = g_timeout_source_new(0);
        g_source_set_callback(v->playback_deadline, playback_ended, v, NULL);
        g_source_attach(v->playback_deadline, NULL);
    }
    g_source_set_ready_time(v->playback_deadline, v->playing_until);
}
static void appended(GObject *source, GAsyncResult *res, gpointer data)
{
    g_autoptr(Request) req = data;
    g_autoptr(json_t) reply = metiq_client_call_finish(METIQ_CLIENT(source), res, NULL);
    Voice *v = current(req, METIQ_CLIENT(source));
    if (!v) return;
    v->pending = FALSE;
    if (!payload(reply)) disconnect(v, "Talk capture stopped.");
    else capture_next(v);
}
static void ended(GObject *source, GAsyncResult *res, gpointer data)
{
    g_autoptr(Request) req = data;
    g_autoptr(json_t) reply = metiq_client_call_finish(METIQ_CLIENT(source), res, NULL);
    Voice *v = current(req, METIQ_CLIENT(source));
    if (!v) return;
    v->pending = FALSE;
    if (!payload(reply)) disconnect(v, "The daemon did not end the turn.");
    else set_turn(v, v->pressed);
}
static void capture_next(Voice *v)
{
    if (!v->recording || v->pending) return;
    if (!v->chunks.pending) v->chunks.pending = talk_audio_pull(v->device);
    g_autofree char *encoded = talk_chunks_take(&v->chunks);
    if (encoded) {
        g_autoptr(json_t) params = json_pack("{s:s,s:s}", "session_id", v->id, "audioBase64", encoded);
        v->pending = TRUE;
        rpc(v, "talk.session.appendAudio", params, appended);
    } else if (talk_drained_method(v->pressed)) {
        v->recording = FALSE;
        v->suppress = FALSE;
        v->pending = TRUE;
        gtk_button_set_label(GTK_BUTTON(v->turn), "Start Turn");
        session_rpc(v, talk_drained_method(v->pressed), ended);
    } else if (!v->audio_watch) {
        v->audio_watch = g_unix_fd_add(talk_audio_fd(v->device), G_IO_IN, audio_ready, v);
    }
}

static void started(GObject *source, GAsyncResult *res, gpointer data)
{
    g_autoptr(Request) req = data;
    g_autoptr(json_t) reply = metiq_client_call_finish(METIQ_CLIENT(source), res, NULL);
    Voice *v = current(req, METIQ_CLIENT(source));
    if (!v) return;
    v->pending = FALSE;
    if (!payload(reply)) { disconnect(v, "The daemon did not start the turn."); return; }
    v->recording = TRUE;
    gtk_button_set_label(GTK_BUTTON(v->turn), "End Turn");
    talk_audio_record(v->device, v->pressed);
    capture_next(v);
}
static void cancelled_output(GObject *source, GAsyncResult *res, gpointer data)
{
    g_autoptr(Request) req = data;
    g_autoptr(json_t) reply = metiq_client_call_finish(METIQ_CLIENT(source), res, NULL);
    Voice *v = current(req, METIQ_CLIENT(source));
    if (!v) return;
    v->pending = FALSE;
    if (!json_is_true(json_object_get(payload(reply), "cancelled"))) disconnect(v, "The daemon did not interrupt playback.");
    else if (v->pressed && !v->recording) {
        v->pending = TRUE;
        session_rpc(v, "talk.session.startTurn", started);
    }
}
static void flush_playback(gpointer data) { talk_audio_flush(((Voice *)data)->device); }
static void cancel_playback(gpointer data)
{
    Voice *v = data;
    v->pending = TRUE;
    session_rpc(v, "talk.session.cancelOutput", cancelled_output);
}
static void interrupt(Voice *v)
{
    if (!v->device || v->pending || v->suppress) return;
    monitor_stop(v);
    talk_barge_in(&v->suppress, flush_playback, cancel_playback, v);
}
static void set_turn(Voice *v, gboolean pressed)
{
    if (!v->device) return;
    v->pressed = pressed;
    if (!pressed && v->recording) {
        talk_audio_record(v->device, FALSE);
        g_clear_handle_id(&v->audio_watch, g_source_remove);
        capture_next(v);
    } else if (pressed && !v->recording && !v->pending) {
        if (v->suppress) {
            v->pending = TRUE;
            session_rpc(v, "talk.session.startTurn", started);
        } else interrupt(v);
    }
}
static void turn_clicked(GtkButton *button G_GNUC_UNUSED, Voice *v) { set_turn(v, !v->pressed); }
static void interrupt_clicked(GtkButton *button G_GNUC_UNUSED, Voice *v) { if (!v->recording) interrupt(v); }
static gboolean key_down(GtkEventControllerKey *k G_GNUC_UNUSED, guint key, guint code G_GNUC_UNUSED, GdkModifierType mods G_GNUC_UNUSED, Voice *v)
{
    if (key != GDK_KEY_F8 || !v->device) return FALSE;
    if (!v->pressed) set_turn(v, TRUE);
    return TRUE;
}
static void key_up(GtkEventControllerKey *k G_GNUC_UNUSED, guint key, guint code G_GNUC_UNUSED, GdkModifierType mods G_GNUC_UNUSED, Voice *v)
{
    if (key == GDK_KEY_F8) set_turn(v, FALSE);
}

static gboolean device_error(gpointer data)
{
    Voice *v = data;
    gtk_widget_set_visible(v->privacy, TRUE);
    disconnect(v, "Audio device unavailable. Check microphone permissions in system settings.");
    return G_SOURCE_REMOVE;
}

static void created(GObject *source, GAsyncResult *res, gpointer data)
{
    g_autoptr(Request) req = data;
    g_autoptr(json_t) reply = metiq_client_call_finish(METIQ_CLIENT(source), res, NULL);
    Voice *v = current(req, METIQ_CLIENT(source));
    if (!v) return;
    json_t *p = payload(reply);
    v->input = v->output = (TalkFormat){0};
    v->id = g_strdup(app_string(p, "sessionId"));
    if (!v->id || !parse_format(json_object_get(p, "inputAudio"), &v->input, FALSE) ||
        !parse_format(json_object_get(p, "outputAudio"), &v->output, TRUE) ||
        !(v->device = talk_audio_open(v->input, v->output))) {
        gtk_widget_set_visible(v->privacy, TRUE);
        disconnect(v, "Talk could not start. Check microphone access in system settings.");
        return;
    }
    talk_audio_on_error(v->device, device_error, v);
    gtk_widget_set_sensitive(v->turn, TRUE);
    gtk_widget_set_sensitive(v->interrupt, TRUE);
    gtk_label_set_text(GTK_LABEL(v->status), "Talk is ready. Hold F8 to speak.");
    receive(v->events, v);
}
static void subscribed(GObject *source, GAsyncResult *res, gpointer data)
{
    g_autoptr(Request) req = data;
    g_autoptr(MetiqSubscription) sub = metiq_client_subscribe_finish(METIQ_CLIENT(source), res, NULL);
    Voice *v = current(req, METIQ_CLIENT(source));
    if (!v) return;
    if (!sub) { disconnect(v, "Talk audio events are unavailable."); return; }
    v->events = g_steal_pointer(&sub);
    g_signal_connect(v->events, "available", G_CALLBACK(receive), v);
    const char *mode = gtk_drop_down_get_selected(GTK_DROP_DOWN(v->mode)) == 1 ? "transcription" : "realtime";
    g_autoptr(json_t) params = json_pack("{s:s}", "mode", mode);
    rpc(v, "talk.session.create", params, created);
}
static void configured(GObject *source, GAsyncResult *res, gpointer data)
{
    g_autoptr(Request) req = data;
    MetiqClient *c = METIQ_CLIENT(source);
    g_autoptr(json_t) reply = metiq_client_call_finish(c, res, NULL);
    Voice *v = current(req, c);
    if (!v) return;
    if (!payload(reply)) { disconnect(v, "Talk configuration is unavailable."); return; }
    json_t *config = json_object_get(payload(reply), "config");
    json_t *sensitivity = json_object_get(json_object_get(config, "talk"), "barge_in_sensitivity");
    v->sensitivity = json_is_number(sensitivity) ? CLAMP(json_number_value(sensitivity), 0., 1.) : 0.5;
    const char *events[] = {AUDIO, CLOSED, TRANSCRIPT, NULL};
    metiq_client_subscribe_async(c, metiq_client_generation(c), events, 32, NULL, subscribed, request(v));
}
static void opened(GObject *source, GAsyncResult *res, gpointer data)
{
    g_autoptr(GtkWindow) window = data;
    MetiqClient *c = METIQ_CLIENT(source);
    gboolean ok = metiq_client_open_finish(c, res, NULL);
    Voice *v = g_object_get_data(G_OBJECT(window), "talk");
    if (!gtk_widget_get_visible(GTK_WIDGET(window)) || v->client != c) return;
    if (!ok || app_surface_hello_gate(metiq_client_hello(c), app_surface_feature(METIQ_DESKTOP_FEATURE_talk_relay)) != SURFACE_OK) {
        disconnect(v, "Talk is unavailable on this daemon.");
        return;
    }
    g_autoptr(json_t) params = json_object();
    rpc(v, "talk.config", params, configured);
}
static void start(GtkButton *button G_GNUC_UNUSED, Voice *v)
{
    gtk_widget_set_sensitive(v->connect, FALSE);
    gtk_label_set_text(GTK_LABEL(v->status), "Connecting talk…");
    metiq_client_open_async(v->client, NULL, NULL, opened, g_object_ref(v->window));
}
static void socket_closed(MetiqClient *c G_GNUC_UNUSED, guint64 gen G_GNUC_UNUSED, GError *error G_GNUC_UNUSED, Voice *v)
{
    stop(v, "Talk ended. Start talk to reconnect.");
}
static void unmapped(GtkWidget *window G_GNUC_UNUSED, Voice *v)
{
    if (g_object_get_data(G_OBJECT(v->app), "active-talk") == v)
        g_object_set_data(G_OBJECT(v->app), "active-talk", NULL);
    disconnect(v, NULL);
    g_action_group_activate_action(G_ACTION_GROUP(v->app), "wake-talk-state", NULL);
}

void talk_global_ptt(gboolean pressed, gpointer app)
{
    Voice *v = g_object_get_data(G_OBJECT(app), "active-talk");
    if (!v || !v->device || pressed == v->global_held) return;
    v->global_held = pressed;
    set_turn(v, pressed);
}
static void activation(GtkWindow *window, GParamSpec *spec G_GNUC_UNUSED, Voice *v)
{
    if (!gtk_window_is_active(window) && !v->global_held) set_turn(v, FALSE);
}

static void open_privacy(GtkButton *button G_GNUC_UNUSED, Voice *v)
{
    g_autofree char *program = g_find_program_in_path("gnome-control-center");
    if (program) {
        g_autofree char *quoted = g_shell_quote(program);
        g_autofree char *command = g_strconcat(quoted, " privacy", NULL);
        g_autoptr(GAppInfo) settings = g_app_info_create_from_commandline(command, "Privacy Settings", 0, NULL);
        if (settings && g_app_info_launch(settings, NULL, NULL, NULL)) return;
    }
    gtk_label_set_text(GTK_LABEL(v->status), "Open your desktop’s privacy settings and allow Metiq to use the microphone.");
}
void talk_present(GApplication *app, GtkWindow *parent, const json_t *profile, MetiqVault *vault)
{
    g_autofree char *slot = app_profile_slot(profile);
    MetiqClientOptions options = {.endpoint = app_string(profile, "endpoint"), .profile = slot,
        .client_id = "metiq-gtk", .version = "0.1.0", .platform = "linux", .mode = "ui",
        .device_family = "desktop", .require_device_token = TRUE};
    MetiqClient *client = metiq_client_new(&options, vault, NULL);
    if (!client) return;
    Voice *v = g_new0(Voice, 1);
    v->client = client;
    v->app = app;
    if (g_object_get_data(G_OBJECT(app), "active-talk")) { free_voice(v); return; }
    g_object_set_data(G_OBJECT(app), "active-talk", v);
    g_action_group_activate_action(G_ACTION_GROUP(app), "wake-talk-state", NULL);
    v->window = GTK_WINDOW(gtk_window_new());
    gtk_window_set_title(v->window, "Talk");
    gtk_window_set_transient_for(v->window, parent);
    gtk_window_set_destroy_with_parent(v->window, TRUE);
    gtk_window_set_modal(v->window, TRUE);
    GtkWidget *box = gtk_box_new(GTK_ORIENTATION_VERTICAL, 8);
    gtk_widget_set_margin_start(box, 16);
    gtk_widget_set_margin_end(box, 16);
    gtk_widget_set_margin_top(box, 16);
    gtk_widget_set_margin_bottom(box, 16);
    gtk_window_set_child(v->window, box);
    v->status = gtk_label_new(talk_audio_available() ?
        "Starting talk uses your microphone and sends audio to the selected daemon. Metiq does not save recordings." :
        "Talk requires GStreamer with PipeWire and WebRTC audio processing.");
    gtk_label_set_wrap(GTK_LABEL(v->status), TRUE);
    gtk_label_set_max_width_chars(GTK_LABEL(v->status), 50);
    gtk_box_append(GTK_BOX(box), v->status);
    v->mode = gtk_drop_down_new_from_strings((const char *[]){"Voice conversation", "Transcription", NULL});
    gtk_accessible_update_property(GTK_ACCESSIBLE(v->mode), GTK_ACCESSIBLE_PROPERTY_LABEL, "Talk mode", -1);
    gtk_box_append(GTK_BOX(box), v->mode);
    v->connect = gtk_button_new_with_label("Start Talk");
    v->turn = gtk_button_new_with_label("Start Turn");
    v->interrupt = gtk_button_new_with_label("Interrupt");
    v->privacy = gtk_button_new_with_label("Open Privacy Settings");
    gtk_widget_set_visible(v->privacy, FALSE);
    g_signal_connect(v->privacy, "clicked", G_CALLBACK(open_privacy), v);
    gtk_box_append(GTK_BOX(box), v->privacy);
    gtk_widget_set_sensitive(v->connect, talk_audio_available());
    gtk_widget_set_sensitive(v->turn, FALSE);
    gtk_widget_set_sensitive(v->interrupt, FALSE);
    gtk_box_append(GTK_BOX(box), v->connect);
    gtk_box_append(GTK_BOX(box), v->turn);
    gtk_box_append(GTK_BOX(box), v->interrupt);
    g_signal_connect(v->connect, "clicked", G_CALLBACK(start), v);
    g_signal_connect(v->turn, "clicked", G_CALLBACK(turn_clicked), v);
    g_signal_connect(v->interrupt, "clicked", G_CALLBACK(interrupt_clicked), v);
    g_signal_connect(client, "closed", G_CALLBACK(socket_closed), v);
    GtkEventController *keys = gtk_event_controller_key_new();
    g_signal_connect(keys, "key-pressed", G_CALLBACK(key_down), v);
    g_signal_connect(keys, "key-released", G_CALLBACK(key_up), v);
    gtk_widget_add_controller(GTK_WIDGET(v->window), keys);
    g_signal_connect(v->window, "unmap", G_CALLBACK(unmapped), v);
    g_signal_connect(v->window, "notify::is-active", G_CALLBACK(activation), v);
    g_object_set_data_full(G_OBJECT(v->window), "talk", v, free_voice);
    gtk_window_present(v->window);
}

typedef struct {
    GtkWindow *parent;
    MetiqClient *peer;
    char *text;
    guint64 ticket;
} SpeechRequest;

static void speech_request_free(SpeechRequest *r)
{
    metiq_client_close(r->peer);
    g_object_unref(r->peer);
    g_object_unref(r->parent);
    g_free(r->text);
    g_free(r);
}

static void speech_ready(GObject *source, GAsyncResult *res, gpointer data)
{
    SpeechRequest *r = data;
    g_autoptr(json_t) reply = metiq_client_call_finish(METIQ_CLIENT(source), res, NULL);
    const char *encoded = app_string(payload(reply), "audioBase64");
    if (encoded && gtk_widget_get_visible(GTK_WIDGET(r->parent)) &&
        GPOINTER_TO_UINT(g_object_get_data(G_OBJECT(r->parent), "talk-speech-ticket")) == r->ticket) {
        gsize count = 0;
        g_autofree guchar *pcm = g_base64_decode(encoded, &count);
        g_object_set_data_full(G_OBJECT(r->parent), "talk-speech", talk_speech_play(pcm, count),
                               (GDestroyNotify)talk_speech_stop);
    }
    speech_request_free(r);
}

static void speech_open(GObject *source, GAsyncResult *res, gpointer data)
{
    SpeechRequest *r = data;
    if (!metiq_client_open_finish(METIQ_CLIENT(source), res, NULL) ||
        app_surface_hello_gate(metiq_client_hello(r->peer), app_surface_feature(METIQ_DESKTOP_FEATURE_talk_speak)) != SURFACE_OK) {
        speech_request_free(r);
        return;
    }
    g_autoptr(json_t) params = json_pack("{s:s,s:b}", "text", r->text, "inlineOnly", 1);
    metiq_client_call_async(r->peer, metiq_client_generation(r->peer), "talk.speak", params, NULL, speech_ready, r);
}

void talk_read_aloud(GtkWindow *parent, const json_t *profile, MetiqVault *vault, const char *text)
{
    if (!text || !*text) return;
    g_autofree char *slot = app_profile_slot(profile);
    MetiqClientOptions options = {.endpoint = app_string(profile, "endpoint"), .profile = slot,
        .client_id = "metiq-gtk", .version = "0.1.0", .platform = "linux", .mode = "ui",
        .device_family = "desktop", .require_device_token = TRUE};
    MetiqClient *peer = metiq_client_new(&options, vault, NULL);
    if (!peer) return;
    guint ticket = 1 + GPOINTER_TO_UINT(g_object_get_data(G_OBJECT(parent), "talk-speech-ticket"));
    g_object_set_data(G_OBJECT(parent), "talk-speech-ticket", GUINT_TO_POINTER(ticket));
    g_object_set_data(G_OBJECT(parent), "talk-speech", NULL);
    SpeechRequest *r = g_new(SpeechRequest, 1);
    *r = (SpeechRequest){g_object_ref(parent), peer, g_strdup(text), ticket};
    metiq_client_open_async(peer, NULL, NULL, speech_open, r);
}
