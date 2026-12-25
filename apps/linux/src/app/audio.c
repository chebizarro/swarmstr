#include "audio.h"

#ifdef METIQ_HAVE_GSTREAMER
#include <gst/app/gstappsrc.h>
#include <gst/app/gstappsink.h>
#include <unistd.h>
#include <fcntl.h>
#include <errno.h>

struct TalkAudio {
    GstElement *pipe, *sink, *source, *valve;
    int notify[2];
    TalkFormat output;
    guint bus_watch;
    GSourceFunc error;
    gpointer error_data;
};

gboolean talk_audio_available(void)
{
    if (!gst_init_check(NULL, NULL, NULL)) return FALSE;
    const char *plugins[] = {"pipewiresrc", "pipewiresink", "webrtcdsp", "webrtcechoprobe", "appsrc", "appsink"};
    for (guint i = 0; i < G_N_ELEMENTS(plugins); i++) {
        GstElementFactory *factory = gst_element_factory_find(plugins[i]);
        if (!factory) return FALSE;
        gst_object_unref(factory);
    }
    return TRUE;
}

static GstFlowReturn sample_ready(GstAppSink *sink G_GNUC_UNUSED, gpointer data)
{
    TalkAudio *a = data;
    return write(a->notify[1], ".", 1) >= 0 || errno == EAGAIN ? GST_FLOW_OK : GST_FLOW_ERROR;
}

TalkAudio *talk_audio_open(TalkFormat input, TalkFormat output)
{
    if (!talk_audio_available()) return NULL;
    TalkAudio *a = g_new0(TalkAudio, 1);
    a->notify[0] = a->notify[1] = -1;
    a->output = output;
    const guint rate = output.rate ? output.rate : 48000;
    const guint channels = output.channels ? output.channels : 1;
    g_autofree char *pipeline = g_strdup_printf(
        "appsrc name=render is-live=true format=time do-timestamp=true max-bytes=%u ! "
        "audio/x-raw,format=S16LE,layout=interleaved,rate=%u,channels=%u ! "
        "audioconvert ! audioresample ! audio/x-raw,format=S16LE,rate=48000,channels=1 ! "
        "webrtcechoprobe name=probe ! pipewiresink sync=false "
        "pipewiresrc ! audioconvert ! audioresample ! audio/x-raw,format=S16LE,rate=48000,channels=1 ! "
        "webrtcdsp probe=probe echo-cancel=true ! valve name=gate drop=true ! audioconvert ! audioresample ! "
        "audio/x-raw,format=S16LE,layout=interleaved,rate=%u,channels=%u ! "
        "appsink name=mic emit-signals=true sync=false max-buffers=16",
        rate * channels * 2, rate, channels, input.rate, input.channels);
    g_autoptr(GError) error = NULL;
    a->pipe = gst_parse_launch(pipeline, &error);
    if (error || !a->pipe || pipe(a->notify)) goto fail;
    for (guint i = 0; i < 2; i++)
        if (fcntl(a->notify[i], F_SETFL, O_NONBLOCK) || fcntl(a->notify[i], F_SETFD, FD_CLOEXEC)) goto fail;
    a->source = gst_bin_get_by_name(GST_BIN(a->pipe), "render");
    a->sink = gst_bin_get_by_name(GST_BIN(a->pipe), "mic");
    a->valve = gst_bin_get_by_name(GST_BIN(a->pipe), "gate");
    g_signal_connect(a->sink, "new-sample", G_CALLBACK(sample_ready), a);
    if (gst_element_set_state(a->pipe, GST_STATE_PLAYING) == GST_STATE_CHANGE_FAILURE) goto fail;
    return a;
fail:
    talk_audio_close(a);
    return NULL;
}

static gboolean audio_bus(GstBus *bus G_GNUC_UNUSED, GstMessage *message, gpointer data)
{
    if (GST_MESSAGE_TYPE(message) != GST_MESSAGE_ERROR) return G_SOURCE_CONTINUE;
    TalkAudio *a = data;
    a->bus_watch = 0;
    a->error(a->error_data);
    return G_SOURCE_REMOVE;
}

void talk_audio_on_error(TalkAudio *a, GSourceFunc callback, gpointer data)
{
    GstBus *bus = gst_element_get_bus(a->pipe);
    a->error = callback;
    a->error_data = data;
    a->bus_watch = gst_bus_add_watch(bus, audio_bus, a);
    gst_object_unref(bus);
}

int talk_audio_fd(TalkAudio *a) { return a->notify[0]; }
void talk_audio_record(TalkAudio *a, gboolean active)
{
    g_object_set(a->valve, "drop", !active, NULL);
}

GBytes *talk_audio_pull(TalkAudio *a)
{
    char token;
    if (read(a->notify[0], &token, 1) != 1) return NULL;
    GstSample *sample = gst_app_sink_try_pull_sample(GST_APP_SINK(a->sink), 0);
    if (!sample) return NULL;
    GstBuffer *buffer = gst_sample_get_buffer(sample);
    gpointer bytes = NULL;
    gsize count = 0;
    if (buffer) gst_buffer_extract_dup(buffer, 0, gst_buffer_get_size(buffer), &bytes, &count);
    gst_sample_unref(sample);
    return g_bytes_new_take(bytes, count);
}

gboolean talk_audio_play(TalkAudio *a, const void *bytes, gsize count)
{
    if (!a->output.channels || count % (2 * a->output.channels) ||
        gst_app_src_get_current_level_bytes(GST_APP_SRC(a->source)) + count > a->output.rate * a->output.channels * 2)
        return FALSE;
    GstBuffer *buffer = gst_buffer_new_allocate(NULL, count, NULL);
    gst_buffer_fill(buffer, 0, bytes, count);
    return gst_app_src_push_buffer(GST_APP_SRC(a->source), buffer) == GST_FLOW_OK;
}

void talk_audio_flush(TalkAudio *a)
{
    /* Reset the appsrc queue and the downstream device queue together. */
    gst_element_set_state(a->pipe, GST_STATE_READY);
    gst_element_set_state(a->pipe, GST_STATE_PLAYING);
    char bytes[32];
    while (read(a->notify[0], bytes, sizeof(bytes)) > 0) {}
}

void talk_audio_close(TalkAudio *a)
{
    if (!a) return;
    g_clear_handle_id(&a->bus_watch, g_source_remove);
    if (a->pipe) gst_element_set_state(a->pipe, GST_STATE_NULL);
    gst_clear_object(&a->valve);
    gst_clear_object(&a->sink);
    gst_clear_object(&a->source);
    gst_clear_object(&a->pipe);
    for (guint i = 0; i < 2; i++) if (a->notify[i] >= 0) close(a->notify[i]);
    g_free(a);
}
#else
gboolean talk_audio_available(void) { return FALSE; }
TalkAudio *talk_audio_open(TalkFormat i G_GNUC_UNUSED, TalkFormat o G_GNUC_UNUSED) { return NULL; }
int talk_audio_fd(TalkAudio *a G_GNUC_UNUSED) { return -1; }
void talk_audio_on_error(TalkAudio *a G_GNUC_UNUSED, GSourceFunc cb G_GNUC_UNUSED, gpointer p G_GNUC_UNUSED) {}
void talk_audio_record(TalkAudio *a G_GNUC_UNUSED, gboolean active G_GNUC_UNUSED) {}
GBytes *talk_audio_pull(TalkAudio *a G_GNUC_UNUSED) { return NULL; }
gboolean talk_audio_play(TalkAudio *a G_GNUC_UNUSED, const void *b G_GNUC_UNUSED, gsize n G_GNUC_UNUSED) { return FALSE; }
void talk_audio_flush(TalkAudio *a G_GNUC_UNUSED) {}
void talk_audio_close(TalkAudio *a G_GNUC_UNUSED) {}
#endif

#ifdef METIQ_HAVE_GSTREAMER
struct TalkSpeech { GstElement *pipe; guint bus_watch; };

static gboolean speech_bus(GstBus *bus G_GNUC_UNUSED, GstMessage *message, gpointer data)
{
    TalkSpeech *speech = data;
    if (GST_MESSAGE_TYPE(message) != GST_MESSAGE_ERROR && GST_MESSAGE_TYPE(message) != GST_MESSAGE_EOS)
        return G_SOURCE_CONTINUE;
    gst_element_set_state(speech->pipe, GST_STATE_NULL);
    speech->bus_watch = 0;
    return G_SOURCE_REMOVE;
}

TalkSpeech *talk_speech_play(const void *data, gsize size)
{
    if (!gst_init_check(NULL, NULL, NULL) || !size) return NULL;
    g_autoptr(GError) error = NULL;
    GstElement *pipe = gst_parse_launch("appsrc name=pcm ! decodebin caps=audio/x-raw ! audioconvert ! audioresample ! pipewiresink", &error);
    if (error || !pipe) { gst_clear_object(&pipe); return NULL; }
    TalkSpeech *speech = g_new0(TalkSpeech, 1);
    speech->pipe = pipe;
    GstBus *bus = gst_element_get_bus(pipe);
    speech->bus_watch = gst_bus_add_watch(bus, speech_bus, speech);
    gst_object_unref(bus);
    GstElement *source = gst_bin_get_by_name(GST_BIN(pipe), "pcm");
    GstBuffer *buffer = gst_buffer_new_allocate(NULL, size, NULL);
    gst_buffer_fill(buffer, 0, data, size);
    gboolean ok = gst_element_set_state(pipe, GST_STATE_PLAYING) != GST_STATE_CHANGE_FAILURE;
    if (ok) {
        ok = gst_app_src_push_buffer(GST_APP_SRC(source), buffer) == GST_FLOW_OK;
        ok = gst_app_src_end_of_stream(GST_APP_SRC(source)) == GST_FLOW_OK && ok;
    } else gst_buffer_unref(buffer);
    gst_object_unref(source);
    if (ok) return speech;
    talk_speech_stop(speech);
    return NULL;
}

void talk_speech_stop(TalkSpeech *speech)
{
    if (!speech) return;
    g_clear_handle_id(&speech->bus_watch, g_source_remove);
    gst_element_set_state(speech->pipe, GST_STATE_NULL);
    gst_object_unref(speech->pipe);
    g_free(speech);
}
#else
TalkSpeech *talk_speech_play(const void *p G_GNUC_UNUSED, gsize n G_GNUC_UNUSED) { return NULL; }
void talk_speech_stop(TalkSpeech *speech G_GNUC_UNUSED) {}
#endif
