#ifndef UCLIP_DARWIN_BRIDGE_H
#define UCLIP_DARWIN_BRIDGE_H

#include <stddef.h>

typedef struct {
    int status;         // 0 = empty/skipped, 1 = ok, -1 = error
    int via_continuity; // 1 if com.apple.is-remote-clipboard was present (iOS/Apple Universal Clipboard)
    long change_count;
    char *kind;         // "text", "image", "file"
    char *mime_type;
    char *filename;
    char *html;
    unsigned char *data;
    size_t data_len;
} UClipDarwinReadResult;

long uclip_darwin_change_count(void);
void uclip_darwin_read(int sync_images, int sync_files, int sync_remote, size_t max_bytes, const char *saved_path, UClipDarwinReadResult *out);
void uclip_darwin_free_result(UClipDarwinReadResult *res);
long uclip_darwin_write(const char *kind, const char *mime_type, const char *file_path, const char *html, const unsigned char *data, size_t data_len, size_t max_bytes, UClipDarwinReadResult *converted);

#endif
