// Portions of this file are derived from tinygo/builder/nrfutil.go.
// Copyright (c) 2018-2025 The TinyGo Authors. All rights reserved.
// See ../../LICENSES/TinyGo-BSD-3-Clause.txt for license terms.

package firmware

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
)

type jsonManifest struct {
	Manifest struct {
		Application struct {
			BinaryFile     string        `json:"bin_file"`
			DataFile       string        `json:"dat_file"`
			InitPacketData nrfInitPacket `json:"init_packet_data"`
		} `json:"application"`
		DFUVersion float64 `json:"dfu_version"`
	} `json:"manifest"`
}

// nrfInitPacket matches the Nordic/Adafruit nRF52 DFU init packet layout.
type nrfInitPacket struct {
	ApplicationVersion uint32   `json:"application_version"`
	DeviceRevision     uint16   `json:"device_revision"`
	DeviceType         uint16   `json:"device_type"`
	FirmwareCRC16      uint16   `json:"firmware_crc16"`
	SoftDeviceRequired []uint16 `json:"softdevice_req"`
}

func (p nrfInitPacket) createInitPacket() []byte {
	buf := &bytes.Buffer{}
	_ = binary.Write(buf, binary.LittleEndian, p.DeviceType)
	_ = binary.Write(buf, binary.LittleEndian, p.DeviceRevision)
	_ = binary.Write(buf, binary.LittleEndian, p.ApplicationVersion)
	_ = binary.Write(buf, binary.LittleEndian, uint16(len(p.SoftDeviceRequired)))
	_ = binary.Write(buf, binary.LittleEndian, p.SoftDeviceRequired)
	_ = binary.Write(buf, binary.LittleEndian, p.FirmwareCRC16)
	return buf.Bytes()
}

// crc16CCITTFALSE computes CRC-16/CCITT-FALSE (poly 0x1021, init 0xFFFF,
// no input/output reflection, xorout 0x0000; check("123456789") == 0x29B1).
func crc16CCITTFALSE(data []byte) uint16 {
	crc := uint16(0xffff)
	for _, b := range data {
		crc ^= uint16(b) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = (crc << 1) ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// EmitDFUZip builds a Nordic DFU .zip archive containing application.bin,
// application.dat, and manifest.json from an ELF executable.
func EmitDFUZip(infile, outfile string) error {
	_, data, err := ExtractROM(infile)
	if err != nil {
		return err
	}

	buf := &bytes.Buffer{}
	w := zip.NewWriter(buf)

	binw, err := w.Create("application.bin")
	if err != nil {
		return err
	}
	if _, err := binw.Write(data); err != nil {
		return err
	}

	initPacket := nrfInitPacket{
		ApplicationVersion: 0xffff_ffff,
		DeviceRevision:     0xffff,
		DeviceType:         0x0052, // ADAFRUIT_DEVICE_TYPE
		FirmwareCRC16:      crc16CCITTFALSE(data),
		SoftDeviceRequired: []uint16{0xfffe}, // DFU_SOFTDEVICE_ANY
	}

	datw, err := w.Create("application.dat")
	if err != nil {
		return err
	}
	if _, err := datw.Write(initPacket.createInitPacket()); err != nil {
		return err
	}

	manifest := &jsonManifest{}
	manifest.Manifest.Application.BinaryFile = "application.bin"
	manifest.Manifest.Application.DataFile = "application.dat"
	manifest.Manifest.Application.InitPacketData = initPacket
	manifest.Manifest.DFUVersion = 0.5

	jsonw, err := w.Create("manifest.json")
	if err != nil {
		return err
	}
	enc := json.NewEncoder(jsonw)
	enc.SetIndent("", "    ")
	if err := enc.Encode(manifest); err != nil {
		return err
	}

	if err := w.Close(); err != nil {
		return err
	}
	return os.WriteFile(outfile, buf.Bytes(), 0o666)
}
