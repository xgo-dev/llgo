#include <stdint.h>

extern void llgo_rt_ensure_init(void);
extern void llgo_test_run_args(int32_t argc, char **argv);

int main(int argc, char **argv) {
#ifndef GO_C_SHARED
    /* Static archives rely on explicit runtime init unless linked whole-archive. */
    llgo_rt_ensure_init();
#endif
    llgo_test_run_args((int32_t)argc, argv);
    return 0;
}
