#include "hybridgc_pacer.h"

#include <inttypes.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static void print_state(const HGCPacer *p) {
    uint64_t trigger = 0, goal = 0;
    hgc_pacer_trigger(p, &trigger, &goal);
    printf("STATE %" PRIu64 " %" PRIu64 " %.17g %.17g %" PRIu64 " %" PRIu64 " %" PRIu64 " %" PRIu64 " %" PRId64 " %.17g\n",
           trigger,
           goal,
           p->assist_work_per_byte,
           p->cons_mark,
           p->runway,
           p->heap_live,
           p->heap_marked,
           p->triggered,
           p->dedicated_mark_workers,
           p->fractional_utilization_goal);
    fflush(stdout);
}

int main(void) {
    HGCPacer p;
    memset(&p, 0, sizeof(p));

    char line[512];
    while (fgets(line, sizeof(line), stdin)) {
        char cmd[64];
        if (sscanf(line, "%63s", cmd) != 1) {
            continue;
        }
        if (strcmp(cmd, "INIT") == 0) {
            int32_t gogc = 100;
            int64_t mem_limit = INT64_MAX;
            uint64_t default_min = HGC_PACER_DEFAULT_HEAP_MINIMUM;
            if (sscanf(line, "%*s %" SCNd32 " %" SCNd64 " %" SCNu64, &gogc, &mem_limit, &default_min) != 3) {
                fprintf(stderr, "bad INIT line: %s", line);
                return 2;
            }
            hgc_pacer_init(&p, gogc, mem_limit, default_min);
            print_state(&p);
        } else if (strcmp(cmd, "SET_GOGC") == 0) {
            int32_t in = 100;
            int sweep_done = 1;
            if (sscanf(line, "%*s %" SCNd32 " %d", &in, &sweep_done) != 2) {
                fprintf(stderr, "bad SET_GOGC line: %s", line);
                return 2;
            }
            int32_t old = hgc_pacer_set_gc_percent(&p, in);
            hgc_pacer_commit(&p, sweep_done != 0);
            printf("OLD_GOGC %" PRId32 "\n", old);
            print_state(&p);
        } else if (strcmp(cmd, "SET_MEMLIMIT") == 0) {
            int64_t in = INT64_MAX;
            int sweep_done = 1;
            if (sscanf(line, "%*s %" SCNd64 " %d", &in, &sweep_done) != 2) {
                fprintf(stderr, "bad SET_MEMLIMIT line: %s", line);
                return 2;
            }
            int64_t old = hgc_pacer_set_memory_limit(&p, in);
            hgc_pacer_commit(&p, sweep_done != 0);
            printf("OLD_MEMLIMIT %" PRId64 "\n", old);
            print_state(&p);
        } else if (strcmp(cmd, "SET_MEM_STATS") == 0) {
            uint64_t mapped = 0, heap_free = 0, heap_alloc = 0;
            if (sscanf(line, "%*s %" SCNu64 " %" SCNu64 " %" SCNu64, &mapped, &heap_free, &heap_alloc) != 3) {
                fprintf(stderr, "bad SET_MEM_STATS line: %s", line);
                return 2;
            }
            p.mapped_ready = mapped;
            p.heap_free = heap_free;
            p.heap_alloc = heap_alloc;
            print_state(&p);
        } else if (strcmp(cmd, "START_CYCLE") == 0) {
            uint64_t stack_size = 0, globals_size = 0;
            double scannable_frac = 1.0;
            int procs = 1;
            if (sscanf(line, "%*s %" SCNu64 " %" SCNu64 " %lf %d",
                       &stack_size, &globals_size, &scannable_frac, &procs) != 4) {
                fprintf(stderr, "bad START_CYCLE line: %s", line);
                return 2;
            }
            uint64_t trigger = 0, goal = 0;
            hgc_pacer_trigger(&p, &trigger, &goal);
            if (p.heap_marked > trigger) {
                trigger = p.heap_marked;
            }
            p.max_stack_scan = stack_size;
            p.globals_scan = globals_size;
            p.heap_live = trigger;
            p.heap_scan += (uint64_t)((int64_t)((double)(trigger - p.heap_marked) * scannable_frac));
            hgc_pacer_start_cycle(&p, 0, procs);
            print_state(&p);
        } else if (strcmp(cmd, "REVISE") == 0) {
            int64_t d_live = 0, d_scan = 0, d_hwork = 0, d_swork = 0, d_gwork = 0;
            if (sscanf(line, "%*s %" SCNd64 " %" SCNd64 " %" SCNd64 " %" SCNd64 " %" SCNd64,
                       &d_live, &d_scan, &d_hwork, &d_swork, &d_gwork) != 5) {
                fprintf(stderr, "bad REVISE line: %s", line);
                return 2;
            }
            p.heap_live = (uint64_t)((int64_t)p.heap_live + d_live);
            p.heap_scan = (uint64_t)((int64_t)p.heap_scan + d_scan);
            p.heap_scan_work += d_hwork;
            p.stack_scan_work += d_swork;
            p.globals_scan_work += d_gwork;
            hgc_pacer_revise(&p);
            print_state(&p);
        } else if (strcmp(cmd, "END_CYCLE") == 0) {
            uint64_t bytes_marked = 0;
            int64_t assist_time = 0, elapsed = 0;
            int procs = 1, sweep_done = 0;
            if (sscanf(line, "%*s %" SCNu64 " %" SCNd64 " %" SCNd64 " %d %d",
                       &bytes_marked, &assist_time, &elapsed, &procs, &sweep_done) != 5) {
                fprintf(stderr, "bad END_CYCLE line: %s", line);
                return 2;
            }
            p.assist_time_ns = assist_time;
            hgc_pacer_end_cycle(&p, elapsed, procs);
            hgc_pacer_reset_live(&p, bytes_marked);
            hgc_pacer_commit(&p, sweep_done != 0);
            print_state(&p);
        } else if (strcmp(cmd, "QUIT") == 0) {
            break;
        } else {
            fprintf(stderr, "unknown cmd: %s\n", cmd);
            return 2;
        }
    }
    return 0;
}
