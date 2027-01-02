//go:build !llgo || !baremetal

package ccov

func init() {
	cExcluded = append(cExcluded, cExclusion{
		path:   "pkg/esp/ble/ble_glue_bluedroid.c",
		reason: "S31 Bluedroid BLE backend glue over the shared BTDM/Bluedroid stack; requires S31 radio/controller linking, no host harness",
	})
}
