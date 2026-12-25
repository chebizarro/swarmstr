#pragma once
#include <glib.h>

/* All microphone staging is owned by this in-memory cursor. */
typedef struct { GBytes *pending; gsize offset; } TalkChunks;
static inline void talk_chunks_clear(TalkChunks *chunks)
{
    g_clear_pointer(&chunks->pending, g_bytes_unref);
    chunks->offset = 0;
}
static inline char *talk_chunks_take(TalkChunks *chunks)
{
    gsize count = 0;
    const guint8 *bytes = chunks->pending ? g_bytes_get_data(chunks->pending, &count) : NULL;
    if (count == chunks->offset) {
        talk_chunks_clear(chunks);
        return NULL;
    }
    gsize size = MIN(count - chunks->offset, 32768);
    char *encoded = g_base64_encode(bytes + chunks->offset, size);
    chunks->offset += size;
    if (chunks->offset == count) talk_chunks_clear(chunks);
    return encoded;
}
static inline void talk_barge_in(gboolean *muted,
                                 void (*flush)(gpointer), void (*cancel)(gpointer), gpointer data)
{
    *muted = TRUE;
    flush(data);
    cancel(data);
}
