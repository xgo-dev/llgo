package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/espnow"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func main() {
	defer wifi.Finish()
	println("=== esp32c3 baremetal pkg/esp/espnow probe ===")

	// 1. Bring up WiFi driver (STA mode, unassociated is enough for ESP-NOW).
	if err := wifi.Setup(); err != nil {
		println("FAIL wifi.Setup:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("FAIL wifi.EventsRegister:", err.Error())
		return
	}
	_ = wifi.PrintVersion()
	if err := wifi.SetModeSTA(); err != nil {
		println("FAIL wifi.SetModeSTA:", err.Error())
		return
	}
	staStartSub := wifi.Subscribe(wifi.EvStaStart)
	if err := wifi.Start(); err != nil {
		println("FAIL wifi.Start:", err.Error())
		return
	}
	_, _ = staStartSub.Next(5000)
	staStartSub.Close()

	// 2. Init ESP-NOW, check version & own MAC & channel.
	if err := espnow.Init(); err != nil {
		println("FAIL espnow.Init:", err.Error())
		return
	}
	ver, err := espnow.Version()
	if err != nil {
		println("FAIL espnow.Version:", err.Error())
		return
	}
	own := espnow.OwnMAC(espnow.IfSTA)
	println("E1 PASS init ver=", ver, "mac=", espnow.MACString(own))

	if err := espnow.SetChannel(1); err != nil {
		println("FAIL espnow.SetChannel:", err.Error())
		return
	}

	// 3. PMK + broadcast peer + encrypted unicast peer + LMK rotation.
	pmk := [16]uint8{'p', 'm', 'k', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9', 'a', 'b'}
	if err := espnow.SetPMK(pmk); err != nil {
		println("FAIL espnow.SetPMK:", err.Error())
		return
	}
	if err := espnow.AddPeer(espnow.PeerConfig{MAC: espnow.BroadcastMAC}); err != nil {
		println("FAIL AddPeer broadcast:", err.Error())
		return
	}
	fakePeer := [6]uint8{0x02, 0x11, 0x22, 0x33, 0x44, 0x55}
	lmk1 := [16]uint8{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	lmk2 := [16]uint8{16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1}
	if err := espnow.AddPeer(espnow.PeerConfig{
		MAC:     fakePeer,
		Channel: 1,
		If:      espnow.IfSTA,
		Encrypt: true,
		LMK:     lmk1,
	}); err != nil {
		println("FAIL AddPeer encrypted:", err.Error())
		return
	}
	if err := espnow.SetLMK(fakePeer, lmk2); err != nil {
		println("FAIL SetLMK:", err.Error())
		return
	}
	if !espnow.PeerIsKnown(espnow.BroadcastMAC) || !espnow.PeerIsKnown(fakePeer) {
		println("FAIL PeerIsKnown")
		return
	}
	pn, err := espnow.PeerCount()
	if err != nil || pn.Total != 2 || pn.Encrypted != 1 {
		println("FAIL PeerCount total=", pn.Total, "enc=", pn.Encrypted, "err=", err)
		return
	}
	println("E2 PASS peers total=", pn.Total, "encrypted=", pn.Encrypted)

	// 4. Register recv handler and verify broadcast TX + SendDone callbacks.
	recvCount := 0
	espnow.SetRecvHandler(func(from [6]uint8, data []byte) {
		recvCount++
		println("RECV from=", espnow.MACString(from), "len=", len(data))
	})

	for i := range 3 {
		payload := []byte("llgo-espnow-c3-ping-0")
		payload[len(payload)-1] = byte('1' + i)
		res, err := espnow.Broadcast(payload)
		if err != nil {
			println("FAIL Broadcast:", err.Error())
			return
		}
		st, err := res.Wait(2000)
		if err != nil || !st.OK() {
			println("FAIL Broadcast.Wait:", st.String(), "err=", err)
			return
		}
	}
	println("E3 PASS broadcast x3 confirmed")

	// 5. Negative checks: unknown peer rejected synchronously; unacked unicast reports SendFail.
	unknownPeer := [6]uint8{0x02, 0xaa, 0xbb, 0xcc, 0xdd, 0xee}
	if _, err := espnow.Send(unknownPeer, []byte("nope")); esperr.Code(err) != 0x3069 {
		println("FAIL unknown peer code=", esperr.Code(err))
		return
	}
	ures, err := espnow.Send(fakePeer, []byte("no-ack"))
	if err != nil {
		println("FAIL Send fakePeer:", err.Error())
		return
	}
	ust, err := ures.Wait(2000)
	if err != nil || ust != espnow.SendFail {
		println("FAIL fakePeer verdict=", ust.String(), "err=", err)
		return
	}
	println("E4 PASS error-path unknown=NOT_FOUND unicast-no-ack=fail")

	// 6. DeletePeer + Deinit + re-Init + send 1 more broadcast frame.
	if err := espnow.DeletePeer(fakePeer); err != nil {
		println("FAIL DeletePeer:", err.Error())
		return
	}
	if err := espnow.Deinit(); err != nil {
		println("FAIL Deinit:", err.Error())
		return
	}
	if err := espnow.Init(); err != nil {
		println("FAIL re-Init:", err.Error())
		return
	}
	if err := espnow.AddPeer(espnow.PeerConfig{MAC: espnow.BroadcastMAC}); err != nil {
		println("FAIL re-AddPeer broadcast:", err.Error())
		return
	}
	r2, err := espnow.Broadcast([]byte("after-reinit"))
	if err != nil {
		println("FAIL re-Broadcast:", err.Error())
		return
	}
	st2, err := r2.Wait(2000)
	if err != nil || !st2.OK() {
		println("FAIL re-Broadcast.Wait:", st2.String(), "err=", err)
		return
	}
	println("E5 PASS deinit+reinit dropped=", espnow.Dropped(), "recv=", recvCount, "arenaFree=", wifi.HeapFree())
	println("=== ALL DONE (ESPNOW E1-E5 PASS) ===")
}
