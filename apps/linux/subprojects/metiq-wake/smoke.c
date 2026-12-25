#include "spotter.h"

int main(int argc, char **argv)
{
    if (argc != 3) return 2;
    WakeSpotter *spotter = wake_spotter_open(argv[1], argv[2]);
    if (!spotter) return 1;
    int16_t silence[1600] = {0};
    for (int i = 0; i < 20; i++) {
        if (wake_spotter_feed(spotter, silence, 1600)) {
            wake_spotter_close(spotter);
            return 1;
        }
    }
    wake_spotter_close(spotter);
    return 0;
}
