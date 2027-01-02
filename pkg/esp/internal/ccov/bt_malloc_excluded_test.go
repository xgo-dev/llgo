//go:build !llgo || !baremetal

package ccov

func init() {
	cExcluded = append(cExcluded, []cExclusion{
		{path: "pkg/esp/ble/ble_malloc.c", reason: "S31 Bluedroid C allocator bridge; requires the shared OSAL arena and vendor stack, no host harness"},
		{path: "pkg/esp/bt/bt_malloc.c", reason: "S31 classic-BT C allocator bridge; requires the shared OSAL arena and vendor stack, no host harness"},
	}...)
}
