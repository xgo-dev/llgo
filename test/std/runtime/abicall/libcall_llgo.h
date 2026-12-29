#ifndef LLGO_TEST_LIBCALL_H
#define LLGO_TEST_LIBCALL_H

#include <stdint.h>

void *llgo_test_libcall_address(void);
int32_t llgo_test_libcall_errno(void);
int32_t llgo_test_libcall_erange(void);

#endif
