/*
 * Unsupported BT host stubs for pkg/esp/ble glue.
 *
 * Included by a glue backend when the IDF build has BT enabled without the
 * backend's host stack (or has BT disabled). Every entry point the Go side
 * links exists and reports ESP_ERR_NOT_SUPPORTED; the ABI matches ble.go's
 * maximum event payload.
 */

#ifndef LLGO_BLE_GLUE_UNSUPPORTED_H
#define LLGO_BLE_GLUE_UNSUPPORTED_H

/* IDF build without the selected BT host: every entry point exists (the Go side
 * links against these names) and reports that BLE is not in this firmware.
 * Nothing pretends to succeed. */

typedef struct {
    int32_t kind;
    uint32_t op_id;
    uint32_t conn_id;
    int32_t status;
    uint8_t addr[6];
    uint8_t addr_type;
    int8_t rssi;
    uint8_t adv_len;
    uint8_t adv[31];
    uint16_t att_handle;
    uint8_t data_len;
    uint8_t indication;
    uint8_t data[253]; /* MaxData in ble.go: same shape as the real record */
} llgo_ble_event_t;

typedef struct {
    uint8_t uuid_len;
    uint8_t uuid[16];
    uint16_t start_handle;
    uint16_t end_handle;
} llgo_ble_svc_t;

typedef struct {
    uint8_t uuid_len;
    uint8_t uuid[16];
    uint8_t properties;
    uint16_t value_handle;
    uint16_t def_handle;
} llgo_ble_chr_t;

typedef struct {
    uint8_t uuid_len;
    uint8_t uuid[16];
    uint8_t _pad;
    uint16_t n_chars;
} llgo_ble_gsvc_t;

typedef struct {
    uint8_t uuid_len;
    uint8_t uuid[16];
    uint8_t props;
} llgo_ble_gchr_t;

int32_t llgo_ble_init(void) { return ESP_ERR_NOT_SUPPORTED; }
int32_t llgo_ble_deinit(void) { return ESP_ERR_NOT_SUPPORTED; }
int32_t llgo_ble_ready(void) { return 0; }
int32_t llgo_ble_print_version(void) { return ESP_ERR_NOT_SUPPORTED; }
uint32_t llgo_ble_now_ms(void) { return (uint32_t)(esp_timer_get_time() / 1000); }
int32_t llgo_ble_poll(llgo_ble_event_t *out) { (void)out; return 0; }
int32_t llgo_ble_scan_start(int32_t itvl_ms, int32_t window_ms, int32_t passive,
                           int32_t filter_dup, int32_t duration_ms, uint32_t op_id)
{
    (void)itvl_ms; (void)window_ms; (void)passive; (void)filter_dup;
    (void)duration_ms; (void)op_id;
    return ESP_ERR_NOT_SUPPORTED;
}
int32_t llgo_ble_scan_stop(uint32_t op_id) { (void)op_id; return ESP_ERR_NOT_SUPPORTED; }
int32_t llgo_ble_connect(const uint8_t *addr, int32_t addr_type, int32_t timeout_ms,
                        uint32_t op_id)
{
    (void)addr; (void)addr_type; (void)timeout_ms; (void)op_id;
    return ESP_ERR_NOT_SUPPORTED;
}
int32_t llgo_ble_cancel(uint32_t op_id) { (void)op_id; return ESP_ERR_NOT_SUPPORTED; }
int32_t llgo_ble_disconnect(uint32_t conn_id) { (void)conn_id; return ESP_ERR_NOT_SUPPORTED; }
int32_t llgo_ble_disc_svcs(uint32_t conn_id, uint32_t op_id)
{
    (void)conn_id; (void)op_id;
    return ESP_ERR_NOT_SUPPORTED;
}
int32_t llgo_ble_disc_chrs(uint32_t conn_id, uint16_t start_handle, uint16_t end_handle,
                           uint32_t op_id)
{
    (void)conn_id; (void)start_handle; (void)end_handle; (void)op_id;
    return ESP_ERR_NOT_SUPPORTED;
}
int32_t llgo_ble_read(uint32_t conn_id, uint16_t handle, uint32_t op_id)
{
    (void)conn_id; (void)handle; (void)op_id;
    return ESP_ERR_NOT_SUPPORTED;
}
int32_t llgo_ble_write(uint32_t conn_id, uint16_t handle, const uint8_t *data, int32_t len,
                       int32_t mode, uint32_t op_id)
{
    (void)conn_id; (void)handle; (void)data; (void)len; (void)mode; (void)op_id;
    return ESP_ERR_NOT_SUPPORTED;
}
int32_t llgo_ble_svc_count(uint32_t conn_id) { (void)conn_id; return 0; }
int32_t llgo_ble_svc_at(uint32_t conn_id, int32_t idx, llgo_ble_svc_t *out)
{
    (void)conn_id; (void)idx; (void)out;
    return 0;
}
int32_t llgo_ble_chr_count(uint32_t conn_id) { (void)conn_id; return 0; }
int32_t llgo_ble_chr_at(uint32_t conn_id, int32_t idx, llgo_ble_chr_t *out)
{
    (void)conn_id; (void)idx; (void)out;
    return 0;
}
int32_t llgo_ble_mtu(uint32_t conn_id, int32_t *out)
{
    (void)conn_id; (void)out;
    return ESP_ERR_NOT_SUPPORTED;
}

/* The peripheral half: the same names the Go side links, all refusing
 * honestly. */
int32_t llgo_ble_adv_start(const uint8_t *adv, int32_t adv_len, const uint8_t *rsp,
                           int32_t rsp_len, int32_t itvl_ms, int32_t connectable,
                           uint32_t op_id)
{
    (void)adv; (void)adv_len; (void)rsp; (void)rsp_len;
    (void)itvl_ms; (void)connectable; (void)op_id;
    return ESP_ERR_NOT_SUPPORTED;
}
int32_t llgo_ble_adv_stop(uint32_t op_id) { (void)op_id; return ESP_ERR_NOT_SUPPORTED; }
int32_t llgo_ble_gatts_declare(const llgo_ble_gsvc_t *svcs, int32_t nsvc,
                               const llgo_ble_gchr_t *chrs, int32_t nchr, uint32_t op_id)
{
    (void)svcs; (void)nsvc; (void)chrs; (void)nchr; (void)op_id;
    return ESP_ERR_NOT_SUPPORTED;
}
int32_t llgo_ble_gatts_attr(int32_t idx, uint16_t *out)
{
    (void)idx; (void)out;
    return 0;
}
int32_t llgo_ble_gatts_value(uint16_t handle, const uint8_t *data, int32_t len)
{
    (void)handle; (void)data; (void)len;
    return ESP_ERR_NOT_SUPPORTED;
}
int32_t llgo_ble_gatts_notify(uint32_t conn_id, uint16_t handle, const uint8_t *data,
                              int32_t len, int32_t indicate)
{
    (void)conn_id; (void)handle; (void)data; (void)len; (void)indicate;
    return ESP_ERR_NOT_SUPPORTED;
}
int32_t llgo_ble_gatts_close(uint32_t conn_id) { (void)conn_id; return ESP_ERR_NOT_SUPPORTED; }
int32_t llgo_ble_security(int32_t io_cap, int32_t mitm, int32_t bond, uint32_t passkey,
                          int32_t key_size)
{
    (void)io_cap; (void)mitm; (void)bond; (void)passkey; (void)key_size;
    return ESP_ERR_NOT_SUPPORTED;
}

int32_t llgo_ble_security_request(uint32_t conn_id)
{
    (void)conn_id;
    return ESP_ERR_NOT_SUPPORTED;
}

int32_t llgo_ble_backend_name(uint8_t *buf, int32_t n)
{
    static const char name[] = "none";
    int32_t i = 0;
    if (n <= 0) {
        return 0;
    }
    for (; name[i] != 0 && i < n - 1; i++) {
        buf[i] = (uint8_t)name[i];
    }
    return i;
}


#endif /* LLGO_BLE_GLUE_UNSUPPORTED_H */
