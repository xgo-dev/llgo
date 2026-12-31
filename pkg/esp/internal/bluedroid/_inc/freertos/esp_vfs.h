/* esp_vfs.h shim: types + prototypes only. The classic build runs SPP in
 * callback mode (ESP_SPP_MODE_CB), so every VFS call site is preprocessor
 * dead; the shapes below keep the headers resolvable (the field list is the
 * subset btc_spp.c's dead VFS initializer names). */
#ifndef ESP_VFS_SHIM_H
#define ESP_VFS_SHIM_H
#include <stddef.h>
#include "esp_err.h"

typedef int esp_vfs_id_t;

typedef struct esp_vfs_fs_ops_t {
    ssize_t (*write)(int fd, const void *data, size_t size);
    int (*close)(int fd);
    ssize_t (*read)(int fd, void *data, size_t size);
} esp_vfs_fs_ops_t;

#define ESP_VFS_FLAG_STATIC 1
#define ESP_VFS_FLAG_DEFAULT 0

int esp_vfs_register_fd(esp_vfs_id_t id, int *fd);
int esp_vfs_unregister_fd(esp_vfs_id_t id, int fd);
int esp_vfs_register_fs_with_id(const esp_vfs_fs_ops_t *fs, int flags,
                                void *ctx, esp_vfs_id_t *id);
int esp_vfs_unregister_with_id(esp_vfs_id_t id);

#endif
