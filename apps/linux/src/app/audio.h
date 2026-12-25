#pragma once
#include <glib.h>

typedef struct TalkAudio TalkAudio;
typedef struct { guint rate, channels; } TalkFormat;
gboolean talk_audio_available(void);
TalkAudio *talk_audio_open(TalkFormat input, TalkFormat output);
void talk_audio_record(TalkAudio *, gboolean);
int talk_audio_fd(TalkAudio *);
void talk_audio_on_error(TalkAudio *, GSourceFunc, gpointer);
GBytes *talk_audio_pull(TalkAudio *);
gboolean talk_audio_play(TalkAudio *, const void *, gsize);
void talk_audio_flush(TalkAudio *);
void talk_audio_close(TalkAudio *);
typedef struct TalkSpeech TalkSpeech;
TalkSpeech *talk_speech_play(const void *, gsize);
void talk_speech_stop(TalkSpeech *);
