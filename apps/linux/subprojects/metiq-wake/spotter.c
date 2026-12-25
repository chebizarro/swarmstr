#include "spotter.h"
#include <pocketsphinx.h>

WakeSpotter *wake_spotter_open(const char *model, const char *dictionary)
{
    ps_config_t *config = ps_config_init(NULL);
    if (!config) return NULL;
    ps_config_set_str(config, "hmm", model);
    ps_config_set_str(config, "dict", dictionary);
    ps_config_set_str(config, "keyphrase", "hey metiq");
    ps_config_set_float(config, "samprate", 16000);
    ps_config_set_float(config, "kws_threshold", 1e-25);
    ps_config_set_str(config, "loglevel", "ERROR");
    ps_decoder_t *decoder = ps_init(config);
    ps_config_free(config);
    if (!decoder) return NULL;
    if (ps_start_utt(decoder) < 0) {
        ps_free(decoder);
        return NULL;
    }
    return (WakeSpotter *)decoder;
}

int wake_spotter_feed(WakeSpotter *spotter, const int16_t *pcm, size_t count)
{
    ps_decoder_t *decoder = (ps_decoder_t *)spotter;
    if (!count) return 0;
    if (ps_process_raw(decoder, pcm, count, 0, 0) < 0) return -1;
    return ps_get_hyp(decoder, NULL) != NULL;
}

void wake_spotter_close(WakeSpotter *spotter)
{
    if (spotter) ps_free((ps_decoder_t *)spotter);
}
