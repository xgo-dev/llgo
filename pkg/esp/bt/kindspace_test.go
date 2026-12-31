package bt_test

import (
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/bt"
	"github.com/xgo-dev/llgo/pkg/esp/bt/a2dpsink"
	"github.com/xgo-dev/llgo/pkg/esp/bt/avrc"
	"github.com/xgo-dev/llgo/pkg/esp/bt/hfpclient"
)

// TestChildProfileKinds pins the event-kind space shared by the bt package
// and its classic-audio children. avrc's volume/connection kinds deliberately
// match a2dpsrc's 21/22; everything else must be distinct.
func TestChildProfileKinds(t *testing.T) {
	list := []struct {
		k    bt.EventKind
		name string
	}{
		{bt.EvSPPInit, "spp.init"}, {bt.EvSPPListen, "spp.listen"},
		{bt.EvSPPConnOpen, "spp.open"}, {bt.EvSPPConnect, "spp.connect"},
		{bt.EvSPPConnClose, "spp.close"}, {bt.EvSPPCong, "spp.cong"},
		{bt.EvSPPStop, "spp.stop"}, {bt.EvSPPUninit, "spp.uninit"},
		{bt.EvACLDisconnect, "acl.disconnect"},
		{bt.EvA2DPConnected, "a2dp.connected"},
		{bt.EvA2DPDisconnected, "a2dp.disconnected"},
		{bt.EvA2DPAudioCfg, "a2dp.audio_cfg"},
		{bt.EvA2DPVolume, "a2dp.volume"},
		{bt.EvGapDiscResult, "gap.disc_result"},
		{bt.EvGapDiscState, "gap.disc_state"},
		{a2dpsink.EvProfState, "sink.prof_state"},
		{a2dpsink.EvAudioState, "sink.audio_state"},
		{avrc.EvProfState, "avrc.prof_state"},
		{avrc.EvPlayStatus, "avrc.play_status"},
		{avrc.EvPassThrough, "avrc.passthrough"},
		{avrc.EvRemoteFeatures, "avrc.remote_features"},
	}
	seen := map[bt.EventKind]string{}
	for _, e := range list {
		if e.k == bt.EvOverflow {
			t.Errorf("%s collides with EvOverflow", e.name)
		}
		if prev, ok := seen[e.k]; ok {
			t.Errorf("kind %d used by both %s and %s", e.k, prev, e.name)
		}
		seen[e.k] = e.name
	}
	if avrc.EvVolume != 21 || avrc.EvAvrcConn != 22 {
		t.Errorf("avrc shared kinds = %d/%d, want 21/22", avrc.EvVolume, avrc.EvAvrcConn)
	}
	if _, ok := seen[avrc.EvVolume]; ok {
		t.Error("avrc shared kind 21 collides with a uniquely owned kind")
	}
	if _, ok := seen[avrc.EvAvrcConn]; ok {
		t.Error("avrc shared kind 22 collides with a uniquely owned kind")
	}
	hfpKinds := []struct {
		k    bt.EventKind
		name string
	}{
		{hfpclient.EvProfState, "hfp.prof_state"},
		{hfpclient.EvConnState, "hfp.conn_state"},
		{hfpclient.EvAudioState, "hfp.audio_state"},
		{hfpclient.EvCall, "hfp.call"},
		{hfpclient.EvCallSetup, "hfp.call_setup"},
		{hfpclient.EvCallHeld, "hfp.call_held"},
		{hfpclient.EvService, "hfp.service"},
		{hfpclient.EvSignal, "hfp.signal"},
		{hfpclient.EvRoaming, "hfp.roaming"},
		{hfpclient.EvBattery, "hfp.battery"},
		{hfpclient.EvVolumeControl, "hfp.volume_control"},
		{hfpclient.EvAtResponse, "hfp.at_response"},
		{hfpclient.EvBTRH, "hfp.btrh"},
		{hfpclient.EvRing, "hfp.ring"},
		{hfpclient.EvVoiceRecognition, "hfp.voice_recognition"},
		{hfpclient.EvInBandRing, "hfp.in_band_ring"},
		{hfpclient.EvClip, "hfp.clip"},
		{hfpclient.EvCcwa, "hfp.ccwa"},
		{hfpclient.EvCnum, "hfp.cnum"},
		{hfpclient.EvOperator, "hfp.operator"},
		{hfpclient.EvBinp, "hfp.binp"},
		{hfpclient.EvCurrentCall, "hfp.current_call"},
	}
	for _, e := range hfpKinds {
		if prev, ok := seen[e.k]; ok {
			t.Errorf("kind %d used by both %s and %s", e.k, prev, e.name)
		}
		seen[e.k] = e.name
	}
}
