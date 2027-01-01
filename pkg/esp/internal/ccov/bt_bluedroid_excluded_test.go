//go:build !llgo || !baremetal

// S31 Bluedroid classic-BT and profile glue coverage scope. These C sources
// are hardware/vendor-stack glue compiled only for ESP32-S31 with the shared
// BTDM controller and Bluedroid archives; no host harness exists. The Go state
// machines and profile APIs are exercised by host tests in pkg/esp/bt.
package ccov

func init() {
	cExcluded = append(cExcluded, []cExclusion{
		{path: "pkg/esp/bt/bt_glue_bluedroid.c", reason: "S31 classic BT/SPP Bluedroid glue; requires the S31 BTDM controller, Bluedroid archives and radio context, no host harness"},
		{path: "pkg/esp/bt/a2dpsink/a2dp_sink_glue.c", reason: "S31 A2DP sink Bluedroid glue; requires the shared classic BT stack and PSRAM PCM ring, no host harness"},
		{path: "pkg/esp/bt/a2dpsrc/a2dp_src_glue.c", reason: "S31 A2DP source Bluedroid glue; requires the shared classic BT stack and PSRAM PCM ring, no host harness"},
		{path: "pkg/esp/bt/avrc/avrc_glue.c", reason: "S31 AVRCP controller Bluedroid glue; requires the shared classic BT stack, no host harness"},
		{path: "pkg/esp/bt/hfpclient/hfp_client_glue.c", reason: "S31 HFP client Bluedroid glue; requires the shared classic BT stack and HCI SCO audio path, no host harness"},
	}...)
}
