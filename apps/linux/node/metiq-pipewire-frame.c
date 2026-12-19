#define _GNU_SOURCE /* locale_t in SPA headers under -std=c11 */
#include "metiq-portal-private.h"
#include <glib-unix.h>
#include <pipewire/pipewire.h>
#include <spa/param/buffers.h>
#include <spa/param/video/format-utils.h>
#include <spa/pod/builder.h>
#include <unistd.h>

typedef struct {
    struct pw_main_loop *main;
    struct pw_context *context;
    struct pw_core *core;
    struct pw_registry *registry;
    struct pw_stream *stream;
    struct spa_hook core_listener, registry_listener, stream_listener;
    struct spa_video_info_raw format;
    guint32 camera;
    guint64 camera_serial;
    int seq;
    gboolean done, failed, expired;
    GdkPixbuf *frame;
} Reader;

static void core_done(void *data, uint32_t id, int seq)
{
    Reader *r = data;
    if (id == PW_ID_CORE && seq == r->seq) r->done = TRUE;
}

static void core_error(void *data, uint32_t id, int seq, int result, const char *message)
{
    (void)id; (void)seq; (void)result; (void)message;
    ((Reader *)data)->failed = TRUE;
}

static const struct pw_core_events core_events = {
    PW_VERSION_CORE_EVENTS, .done = core_done, .error = core_error,
};

static void global(void *data, uint32_t id, uint32_t permissions, const char *type,
    uint32_t version, const struct spa_dict *props)
{
    (void)permissions; (void)version;
    Reader *r = data;
    if (r->camera == PW_ID_ANY && props && !strcmp(type, PW_TYPE_INTERFACE_Node) &&
        !g_strcmp0(spa_dict_lookup(props, PW_KEY_MEDIA_CLASS), "Video/Source") &&
        !g_strcmp0(spa_dict_lookup(props, PW_KEY_MEDIA_ROLE), "Camera")) {
        r->camera = id;
        const char *serial = spa_dict_lookup(props, PW_KEY_OBJECT_SERIAL);
        if (serial) r->camera_serial = g_ascii_strtoull(serial, NULL, 10);
    }
}

static void global_remove(void *data, uint32_t id)
{
    Reader *r = data;
    if (r->camera == id) {
        r->camera = PW_ID_ANY;
        r->camera_serial = 0;
        if (r->stream) r->failed = TRUE;
    }
}

static const struct pw_registry_events registry_events = {
    PW_VERSION_REGISTRY_EVENTS, .global = global, .global_remove = global_remove,
};

static gboolean reader_open(Reader *r, int fd)
{
    static gsize initialized;
    if (g_once_init_enter(&initialized)) {
        pw_init(NULL, NULL);
        g_once_init_leave(&initialized, 1);
    }
    r->camera = PW_ID_ANY;
    r->main = pw_main_loop_new(NULL);
    if (r->main) r->context = pw_context_new(pw_main_loop_get_loop(r->main), NULL, 0);
    if (!r->context) {
        if (fd >= 0) close(fd);
        return FALSE;
    }
    /* connect_fd takes ownership even on failure. */
    r->core = fd < 0 ? pw_context_connect(r->context, NULL, 0)
                     : pw_context_connect_fd(r->context, fd, NULL, 0);
    if (!r->core) return FALSE;
    pw_core_add_listener(r->core, &r->core_listener, &core_events, r);
    return TRUE;
}

static void reader_close(Reader *r)
{
    if (r->stream) {
        spa_hook_remove(&r->stream_listener);
        pw_stream_destroy(r->stream);
    }
    if (r->registry) {
        spa_hook_remove(&r->registry_listener);
        pw_proxy_destroy((struct pw_proxy *)r->registry);
    }
    if (r->core) {
        spa_hook_remove(&r->core_listener);
        pw_core_disconnect(r->core);
    }
    if (r->context) pw_context_destroy(r->context);
    if (r->main) pw_main_loop_destroy(r->main);
}

static gboolean dispatch_pipewire(gint fd, GIOCondition condition, gpointer data)
{
    (void)fd;
    Reader *r = data;
    if (condition & (G_IO_ERR | G_IO_HUP | G_IO_NVAL) ||
        pw_loop_iterate(pw_main_loop_get_loop(r->main), 0) < 0) r->failed = TRUE;
    return r->failed ? G_SOURCE_REMOVE : G_SOURCE_CONTINUE;
}

static gboolean expired(gpointer data)
{
    ((Reader *)data)->expired = TRUE;
    return G_SOURCE_REMOVE;
}

static gboolean cancelled(GCancellable *cancel, gpointer data)
{
    (void)cancel; (void)data;
    return G_SOURCE_REMOVE;
}

static gboolean reader_wait(Reader *r, GMainContext *context, GCancellable *cancel, gboolean probe)
{
    struct pw_loop *loop = pw_main_loop_get_loop(r->main);
    g_autoptr(GSource) events = g_unix_fd_source_new(pw_loop_get_fd(loop), G_IO_IN | G_IO_ERR | G_IO_HUP);
    g_source_set_callback(events, G_SOURCE_FUNC(dispatch_pipewire), r, NULL);
    g_source_attach(events, context);
    g_autoptr(GSource) wake = g_cancellable_source_new(cancel);
    g_source_set_callback(wake, G_SOURCE_FUNC(cancelled), NULL, NULL);
    g_source_attach(wake, context);
    g_autoptr(GSource) timeout = NULL;
    if (probe) {
        /* Discovery watchdog, never a successful completion condition. */
        timeout = g_timeout_source_new_seconds(5);
        g_source_set_callback(timeout, expired, r, NULL);
        g_source_attach(timeout, context);
    }
    pw_loop_enter(loop);
    while (!r->done && !r->failed && !r->expired && !g_cancellable_is_cancelled(cancel))
        g_main_context_iteration(context, TRUE);
    pw_loop_leave(loop);
    if (timeout) g_source_destroy(timeout);
    g_source_destroy(wake);
    g_source_destroy(events);
    return r->done && !r->failed && !g_cancellable_is_cancelled(cancel);
}

static gboolean roundtrip(Reader *r, GMainContext *context, GCancellable *cancel)
{
    r->seq = pw_core_sync(r->core, PW_ID_CORE, 0);
    return r->seq >= 0 && reader_wait(r, context, cancel, TRUE);
}

gboolean metiq_pipewire_available(GCancellable *cancel, GError **error)
{
    Reader r = {0};
    g_autoptr(GMainContext) context = g_main_context_new();
    gboolean ok = !g_cancellable_is_cancelled(cancel) && reader_open(&r, -1) &&
        roundtrip(&r, context, cancel);
    reader_close(&r);
    if (!ok && !g_cancellable_set_error_if_cancelled(cancel, error))
        g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_NOT_SUPPORTED, "PipeWire server unavailable");
    return ok;
}

static void stream_state(void *data, enum pw_stream_state old, enum pw_stream_state state, const char *error)
{
    (void)error;
    if (state == PW_STREAM_STATE_ERROR || (state == PW_STREAM_STATE_UNCONNECTED && old != state))
        ((Reader *)data)->failed = TRUE;
}

static void format_changed(void *data, uint32_t id, const struct spa_pod *param)
{
    Reader *r = data;
    if (id != SPA_PARAM_Format) return;
    if (!param) {
        r->format = (struct spa_video_info_raw){0};
        return;
    }
    uint32_t type, subtype;
    if (spa_format_parse(param, &type, &subtype) < 0 || type != SPA_MEDIA_TYPE_video ||
        subtype != SPA_MEDIA_SUBTYPE_raw || spa_format_video_raw_parse(param, &r->format) < 0) {
        r->failed = TRUE;
        return;
    }
    uint8_t storage[256];
    struct spa_pod_builder b = SPA_POD_BUILDER_INIT(storage, sizeof(storage));
    const struct spa_pod *buffers = spa_pod_builder_add_object(&b,
        SPA_TYPE_OBJECT_ParamBuffers, SPA_PARAM_Buffers,
        SPA_PARAM_BUFFERS_dataType, SPA_POD_CHOICE_FLAGS_Int((1u << SPA_DATA_MemPtr) | (1u << SPA_DATA_MemFd)));
    if (pw_stream_update_params(r->stream, &buffers, 1) < 0) r->failed = TRUE;
}

static guint8 clamp_channel(int v)
{
    return (guint8)CLAMP(v, 0, 255);
}

static void yuv(guint8 *out, int y, int u, int v)
{
    y = 298 * MAX(0, y - 16);
    u -= 128;
    v -= 128;
    out[0] = clamp_channel((y + 409 * v + 128) >> 8);
    out[1] = clamp_channel((y - 100 * u - 208 * v + 128) >> 8);
    out[2] = clamp_channel((y + 516 * u + 128) >> 8);
}

static GdkPixbuf *copy_frame(Reader *r, struct spa_buffer *buffer)
{
    guint w = r->format.size.width, h = r->format.size.height;
    if (!w || !h || w > 8192 || h > 8192 || buffer->n_datas != 1) return NULL;
    struct spa_data *d = &buffer->datas[0];
    guint bad_flags = SPA_CHUNK_FLAG_CORRUPTED;
#ifdef SPA_CHUNK_FLAG_EMPTY
    bad_flags |= SPA_CHUNK_FLAG_EMPTY;
#endif
    if (!d->data || !d->chunk || (d->chunk->flags & bad_flags)) return NULL;
    guint bpp;
    gboolean bgr = FALSE, packed_yuv = FALSE;
    switch (r->format.format) {
    case SPA_VIDEO_FORMAT_RGB: bpp = 3; break;
    case SPA_VIDEO_FORMAT_BGR: bpp = 3; bgr = TRUE; break;
    case SPA_VIDEO_FORMAT_RGBx:
    case SPA_VIDEO_FORMAT_RGBA: bpp = 4; break;
    case SPA_VIDEO_FORMAT_BGRx:
    case SPA_VIDEO_FORMAT_BGRA: bpp = 4; bgr = TRUE; break;
    case SPA_VIDEO_FORMAT_YUY2: bpp = 2; packed_yuv = TRUE; if (w % 2) return NULL; break;
    default: return NULL;
    }
    guint32 offset = d->chunk->offset;
    gint32 stride = d->chunk->stride;
    guint64 bytes = (guint64)(h - 1) * MAX(stride, 0) + w * bpp;
    if (stride < (gint32)(w * bpp) || offset > d->maxsize ||
        bytes > d->maxsize - offset || bytes > d->chunk->size) return NULL;

    /* Sample directly into a bounded RGB pixbuf; never retain a PipeWire buffer. */
    guint edge = MAX(w, h), ow = w, oh = h;
    if (edge > 1280) {
        ow = MAX(1u, w * 1280 / edge);
        oh = MAX(1u, h * 1280 / edge);
    }
    GdkPixbuf *image = gdk_pixbuf_new(GDK_COLORSPACE_RGB, FALSE, 8, ow, oh);
    if (!image) return NULL;
    for (guint y = 0; y < oh; y++) {
        const guint8 *row = (const guint8 *)d->data + offset + (gsize)(y * h / oh) * stride;
        guint8 *out = gdk_pixbuf_get_pixels(image) + y * gdk_pixbuf_get_rowstride(image);
        for (guint x = 0; x < ow; x++, out += 3) {
            guint sx = x * w / ow;
            const guint8 *pixel = row + sx * bpp;
            if (packed_yuv) {
                const guint8 *pair = row + (sx & ~1u) * 2;
                yuv(out, pixel[0], pair[1], pair[3]);
            } else {
                out[0] = pixel[bgr ? 2 : 0]; out[1] = pixel[1]; out[2] = pixel[bgr ? 0 : 2];
            }
        }
    }
    return image;
}

static void process(void *data)
{
    Reader *r = data;
    struct pw_buffer *buffer = pw_stream_dequeue_buffer(r->stream);
    if (!buffer) return;
    if (!r->frame) r->frame = copy_frame(r, buffer->buffer);
    pw_stream_queue_buffer(r->stream, buffer);
    if (r->frame) r->done = TRUE;
}

static const struct pw_stream_events stream_events = {
    PW_VERSION_STREAM_EVENTS, .state_changed = stream_state, .param_changed = format_changed, .process = process,
};

static gboolean grab(Reader *r, guint32 node, guint64 serial, GMainContext *context, GCancellable *cancel)
{
    if (node == PW_ID_ANY) {
        r->registry = pw_core_get_registry(r->core, PW_VERSION_REGISTRY, 0);
        if (!r->registry) return FALSE;
        pw_registry_add_listener(r->registry, &r->registry_listener, &registry_events, r);
        if (!roundtrip(r, context, cancel) || r->camera == PW_ID_ANY) return FALSE;
        node = r->camera;
        serial = r->camera_serial;
    }
    r->done = FALSE;
    struct pw_properties *props = pw_properties_new(PW_KEY_MEDIA_TYPE, "Video",
        PW_KEY_MEDIA_CATEGORY, "Capture", NULL);
    if (!props) return FALSE;
    if (serial) {
        pw_properties_setf(props, PW_KEY_TARGET_OBJECT, "%" G_GUINT64_FORMAT, serial);
        node = PW_ID_ANY;
    }
    r->stream = pw_stream_new(r->core, "Metiq still capture", props);
    if (!r->stream) return FALSE;
    pw_stream_add_listener(r->stream, &r->stream_listener, &stream_events, r);
    uint8_t storage[512];
    struct spa_pod_builder b = SPA_POD_BUILDER_INIT(storage, sizeof(storage));
    const struct spa_pod *format = spa_pod_builder_add_object(&b,
        SPA_TYPE_OBJECT_Format, SPA_PARAM_EnumFormat,
        SPA_FORMAT_mediaType, SPA_POD_Id(SPA_MEDIA_TYPE_video),
        SPA_FORMAT_mediaSubtype, SPA_POD_Id(SPA_MEDIA_SUBTYPE_raw),
        SPA_FORMAT_VIDEO_format, SPA_POD_CHOICE_ENUM_Id(8, SPA_VIDEO_FORMAT_BGRx, SPA_VIDEO_FORMAT_BGRx,
            SPA_VIDEO_FORMAT_RGBx, SPA_VIDEO_FORMAT_BGRA, SPA_VIDEO_FORMAT_RGBA,
            SPA_VIDEO_FORMAT_RGB, SPA_VIDEO_FORMAT_BGR, SPA_VIDEO_FORMAT_YUY2),
        SPA_FORMAT_VIDEO_size, SPA_POD_CHOICE_RANGE_Rectangle(
            &SPA_RECTANGLE(1280, 720), &SPA_RECTANGLE(1, 1), &SPA_RECTANGLE(8192, 8192)));
    return pw_stream_connect(r->stream, PW_DIRECTION_INPUT, node,
        PW_STREAM_FLAG_AUTOCONNECT | PW_STREAM_FLAG_MAP_BUFFERS | PW_STREAM_FLAG_DONT_RECONNECT,
        &format, 1) >= 0 && reader_wait(r, context, cancel, FALSE);
}

GdkPixbuf *metiq_pipewire_frame(int fd, guint32 node, guint64 serial, GMainContext *context,
    GCancellable *cancel, GError **error)
{
    Reader r = {0};
    gboolean ok = reader_open(&r, fd) && grab(&r, node, serial, context, cancel);
    reader_close(&r);
    if (ok) return r.frame;
    g_clear_object(&r.frame);
    if (!g_cancellable_set_error_if_cancelled(cancel, error))
        g_set_error_literal(error, G_IO_ERROR, G_IO_ERROR_FAILED, "could not read a still from the portal PipeWire remote");
    return NULL;
}
