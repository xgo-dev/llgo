#!/usr/bin/env bash
# Rebuild vendor/ (the pinned IDF BT source trees) from the espressif/idf
# docker image. Same discipline as ../esp-wifi-raw/normalize-blobs.sh: the
# image is pinned by digest in btparts/lib/MANIFEST.sha256's header, and
# vendor/MANIFEST.sha256 records every vendored file's sha256.
set -euo pipefail
DIR="$(cd "$(dirname "$0")" && pwd)"
IMG="${IDF_IMAGE:-espressif/idf:latest}"
rm -rf "$DIR/vendor"
mkdir -p "$DIR/vendor/components/bt"
docker run --rm -v "$DIR/vendor:/out" --entrypoint bash "$IMG" -c '
set -e
cd /opt/esp/idf/components/bt
dest=/out/components/bt
mkdir -p $dest/include $dest/controller/esp32s31 $dest/common $dest/porting_btdm $dest/porting $dest/ble_profiles/common $dest/host/nimble
cp -r include/common $dest/include/
cp include/esp32s31/include $dest/include/esp32s31_include.tmp && mkdir -p $dest/include/esp32s31 && mv $dest/include/esp32s31_include.tmp $dest/include/esp32s31/include
cp controller/esp32s31/bt.c controller/esp32s31/btdm_broker.c $dest/controller/esp32s31/
cp -r common/osal $dest/common/
cp -r common/tinycrypt $dest/common/
cp -r common/include $dest/common/
cp -r porting_btdm/controller $dest/porting_btdm/
cp -r porting_btdm/transport $dest/porting_btdm/
cp -r porting/include $dest/porting/
cp -r porting/npl $dest/porting/
cp -r ble_profiles/common/include $dest/ble_profiles/common/
cp -r host/nimble/nimble $dest/host/nimble/
cp -r host/nimble/port $dest/host/nimble/
rm -rf $dest/host/nimble/nimble/{apps,babblesim,docs,qualification,targets,tools,kernel,ext,.git}
rm -rf $dest/host/nimble/nimble/porting/{targets,examples}
'
find "$DIR/vendor" -type f -name "*.c" -o -name "*.h" | sort | xargs shasum -a 256 > "$DIR/vendor/MANIFEST.sha256"
echo "vendor rebuilt: $(wc -l < "$DIR/vendor/MANIFEST.sha256") files"
