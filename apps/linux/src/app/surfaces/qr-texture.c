#include "connections.h"
#include <qrencode.h>

GdkTexture *connections_qr(const char *value)
{
    if (!value || !*value || strlen(value) > 2000) return NULL;
    QRcode *qr = QRcode_encodeString8bit(value, 0, QR_ECLEVEL_M);
    if (!qr) return NULL;
    int width = (qr->width + 8) * 4;
    guint8 *pixels = g_malloc((gsize)width * width * 4);
    memset(pixels, 255, (gsize)width * width * 4);
    for (int y = 0; y < qr->width * 4; y++)
        for (int x = 0; x < qr->width * 4; x++)
            if (qr->data[y / 4 * qr->width + x / 4] & 1)
                memset(pixels + ((y + 16) * width + x + 16) * 4, 0, 3);
    QRcode_free(qr);
    g_autoptr(GBytes) bytes = g_bytes_new_take(pixels, (gsize)width * width * 4);
    return gdk_memory_texture_new(width, width, GDK_MEMORY_R8G8B8A8, bytes, width * 4);
}
