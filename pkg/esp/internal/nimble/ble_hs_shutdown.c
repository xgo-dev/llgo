//go:build llgo && baremetal && (esp32c3flash || esp32s3)

#if defined(__riscv) || defined(__XTENSA__)
/*
 * Licensed to the Apache Software Foundation (ASF) under one
 * or more contributor license agreements.  See the NOTICE file
 * distributed with this work for additional information
 * regarding copyright ownership.  The ASF licenses this file
 * to you under the Apache License, Version 2.0 (the
 * "License"); you may not use this file except in compliance
 * with the License.  You may obtain a copy of the License at
 *
 *  http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing,
 * software distributed under the License is distributed on an
 * "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
 * KIND, either express or implied.  See the License for the
 * specific language governing permissions and limitations
 * under the License.
 */

#ifdef MYNEWT

#include "os/mynewt.h"
#include "ble_hs_priv.h"
#include "host/ble_hs_log.h"

static struct ble_hs_stop_listener ble_hs_shutdown_stop_listener;

/**
 * Called when the host stop procedure has completed.
 */
static void
ble_hs_shutdown_stop_cb(int status, void *arg)
{
    (void)arg;

    SYSDOWN_ASSERT_ACTIVE();

    if (status != 0) {
        BLE_HS_LOG(ERROR, "ble_hs_shutdown: stop completed with error; "
                          "status=%d\n", status);
    }

    /* Indicate to sysdown that the host is fully shut down. */
    sysdown_release();
}

int
ble_hs_shutdown(int reason)
{
    int rc;

    (void)reason;

    /* Ensure this function only gets called by sysdown. */
    SYSDOWN_ASSERT_ACTIVE();

    /* Initiate a host stop procedure. */
    rc = ble_hs_stop(&ble_hs_shutdown_stop_listener, ble_hs_shutdown_stop_cb,
                     NULL);
    switch (rc) {
    case 0:
        /* Stop initiated.  Wait for result to be reported asynchronously. */
        return SYSDOWN_IN_PROGRESS;

    case BLE_HS_EBUSY:
        /* Already stopping.  Wait for result to be reported asynchronously. */
        /* Note: ble_hs_stop() currently remaps EBUSY to 0 internally; kept here for robustness if the API changes. */
        return SYSDOWN_IN_PROGRESS;

    case BLE_HS_EALREADY:
        /* Already stopped.  Shutdown complete. */
        return SYSDOWN_COMPLETE;

    default:
        /* If ble_hs_stop() failed after initiating the stop procedure, the
         * callback has already been (or will be) called, so we must return
         * SYSDOWN_IN_PROGRESS to remain consistent with the sysdown_release()
         * call.
         */
        BLE_HS_LOG(ERROR, "ble_hs_shutdown: failed to stop host; rc=%d\n", rc);
        return SYSDOWN_IN_PROGRESS;
    }
}

#endif

#endif /* __riscv */
