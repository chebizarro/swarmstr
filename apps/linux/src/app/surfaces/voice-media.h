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

/* Classify 10 ms of the first channel at a time, independent of device chunks.
 * The leaky run counter is a short hangover across an unvoiced interval. */
typedef struct { guint n, crossings, run; guint64 energy; gint previous; } TalkVAD;
static inline gboolean talk_vad(TalkVAD *vad, const guint8 *pcm, gsize size,
                                guint rate, guint channels, double sensitivity)
{
    if (!rate || !channels) return FALSE;
    for (gsize i = 0; i + channels * 2 <= size; i += channels * 2) {
        gint sample = (gint16)((guint16)pcm[i] | ((guint16)pcm[i + 1] << 8));
        vad->energy += ABS(sample);
        if ((sample < 0) != (vad->previous < 0)) vad->crossings++;
        vad->previous = sample;
        if (++vad->n < rate / 100) continue;
        gboolean voice = vad->energy > vad->n * (1800 - CLAMP(sensitivity, 0., 1.) * 1500) &&
                         vad->crossings >= 1 && vad->crossings <= 65;
        vad->n = vad->crossings = 0;
        vad->energy = 0;
        vad->run = voice ? vad->run + 1 : vad->run ? vad->run - 1 : 0;
        if (vad->run >= 4) return TRUE;
    }
    return FALSE;
}


static inline gboolean talk_detect_barge_in(TalkVAD *vad, const guint8 *pcm, gsize size,
                                          guint rate, guint channels, double sensitivity,
                                          gboolean muted)
{
    return !muted && talk_vad(vad, pcm, size, rate, channels, sensitivity);
}

static inline const char *talk_drained_method(gboolean pressed)
{
    return pressed ? NULL : "talk.session.endTurn";
}
