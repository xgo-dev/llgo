#include <stdint.h>
/* Config hash of this archive's build inputs (the esp-sr requirement YAML +
 * the shim set). The Go package's EnsureLinked references it so a stale
 * libespsr_cpp_llgo.a fails loudly at link time. */
const uint32_t llgo_espsr_cfg_hash = 0x45535053u; /* "ESPS" */
