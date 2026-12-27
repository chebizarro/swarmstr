#pragma once

#include <gio/gio.h>
#include <sys/types.h>

/* Package pins come from the matching metiq pair at authenticated desktop
 * package build time. Without pins, verify the 8.4 installer generation. */
char *metiq_helper_verify(const char *launcher, uid_t owner, gboolean paired,
                          const char *cli_pin, const char *daemon_pin, const char *release_identity);
