/* esp_heap_caps_init.h shim: the heap registrar declaration (bredr.c names
 * it); there is no capability heap to register in this single-heap build. */
#ifndef HEAP_CAPS_INIT_SHIM_H
#define HEAP_CAPS_INIT_SHIM_H
#include <stddef.h>
void heap_caps_init(void);
#endif
