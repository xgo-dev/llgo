#include <stdint.h>
#include <stddef.h>

extern int espradio_entropy_sar_begin(void);
extern void espradio_entropy_sar_end(void);
extern int espradio_entropy_ready(void);
extern int espradio_entropy_fill(void *buf, size_t len);
extern void esp_fill_random(void *buf, size_t len);

int probe_sar_begin(void) { return espradio_entropy_sar_begin(); }
void probe_sar_end(void) { espradio_entropy_sar_end(); }
int probe_ready(void) { return espradio_entropy_ready(); }
int probe_try_fill(void *buf, size_t len) { return espradio_entropy_fill(buf, len); }
void probe_fill(void *buf, size_t len) { esp_fill_random(buf, len); }
