#pragma once
#include <stddef.h>
#include <stdint.h>

#ifdef _WIN32
#define WAKE_API __declspec(dllexport)
#else
#define WAKE_API __attribute__((visibility("default")))
#endif

typedef struct WakeSpotter WakeSpotter;
WAKE_API WakeSpotter *wake_spotter_open(const char *model, const char *dictionary);
/* 16 kHz signed PCM, mono. -1 = error; 0 = no match; 1 = match. */
WAKE_API int wake_spotter_feed(WakeSpotter *, const int16_t *, size_t);
WAKE_API void wake_spotter_close(WakeSpotter *);
