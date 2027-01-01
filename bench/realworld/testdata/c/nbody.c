#include <inttypes.h>
#include <math.h>
#include <stdint.h>
#include <stdio.h>
#include "bench_clock.h"

typedef struct {
    double x, y, z;
    double vx, vy, vz;
    double mass;
} body_t;

static const double SOLAR_MASS = 4.0 * 3.14159265358979323846 * 3.14159265358979323846;
static const double DAYS_PER_YEAR = 365.24;

static void init_bodies(body_t b[5]) {
    b[0] = (body_t){0, 0, 0, 0, 0, 0, SOLAR_MASS};
    b[1] = (body_t){
        4.84143144246472090e+00, -1.16032004402742839e+00, -1.03622044471123109e-01,
        1.66007664274403694e-03 * DAYS_PER_YEAR, 7.69901118419740425e-03 * DAYS_PER_YEAR, -6.90460016972063023e-05 * DAYS_PER_YEAR,
        9.54791938424326609e-04 * SOLAR_MASS
    };
    b[2] = (body_t){
        8.34336671824457987e+00, 4.12479856412430479e+00, -4.03523417114321381e-01,
        -2.76742510726862411e-03 * DAYS_PER_YEAR, 4.99852801234917238e-03 * DAYS_PER_YEAR, 2.30417297573763929e-05 * DAYS_PER_YEAR,
        2.85885980666130812e-04 * SOLAR_MASS
    };
    b[3] = (body_t){
        1.28943695621391310e+01, -1.51111514016986312e+01, -2.23307578892655734e-01,
        2.96460137564761618e-03 * DAYS_PER_YEAR, 2.37847173959480950e-03 * DAYS_PER_YEAR, -2.96589568540237556e-05 * DAYS_PER_YEAR,
        4.36624404335156298e-05 * SOLAR_MASS
    };
    b[4] = (body_t){
        1.53796971148509165e+01, -2.59193146099879641e+01, 1.79258772950371181e-01,
        2.68067772490389322e-03 * DAYS_PER_YEAR, 1.62824170038242295e-03 * DAYS_PER_YEAR, -9.51592254519715870e-05 * DAYS_PER_YEAR,
        5.15138902046611451e-05 * SOLAR_MASS
    };
    double px = 0, py = 0, pz = 0;
    for (int i = 0; i < 5; i++) {
        px += b[i].vx * b[i].mass;
        py += b[i].vy * b[i].mass;
        pz += b[i].vz * b[i].mass;
    }
    b[0].vx = -px / SOLAR_MASS;
    b[0].vy = -py / SOLAR_MASS;
    b[0].vz = -pz / SOLAR_MASS;
}

static void advance_bodies(body_t b[5], double dt) {
    for (int i = 0; i < 5; i++) {
        body_t *bi = &b[i];
        for (int j = i + 1; j < 5; j++) {
            body_t *bj = &b[j];
            double dx = bi->x - bj->x;
            double dy = bi->y - bj->y;
            double dz = bi->z - bj->z;
            double d2 = dx * dx + dy * dy + dz * dz;
            double mag = dt / (d2 * sqrt(d2));
            double mi = bi->mass * mag;
            double mj = bj->mass * mag;
            bi->vx -= dx * mj;
            bi->vy -= dy * mj;
            bi->vz -= dz * mj;
            bj->vx += dx * mi;
            bj->vy += dy * mi;
            bj->vz += dz * mi;
        }
    }
    for (int i = 0; i < 5; i++) {
        b[i].x += dt * b[i].vx;
        b[i].y += dt * b[i].vy;
        b[i].z += dt * b[i].vz;
    }
}

static double body_energy(const body_t b[5]) {
    double e = 0.0;
    for (int i = 0; i < 5; i++) {
        const body_t *bi = &b[i];
        e += 0.5 * bi->mass * (bi->vx * bi->vx + bi->vy * bi->vy + bi->vz * bi->vz);
        for (int j = i + 1; j < 5; j++) {
            const body_t *bj = &b[j];
            double dx = bi->x - bj->x;
            double dy = bi->y - bj->y;
            double dz = bi->z - bj->z;
            e -= (bi->mass * bj->mass) / sqrt(dx * dx + dy * dy + dz * dz);
        }
    }
    return e;
}

#if defined(_MSC_VER)
__declspec(noinline)
#else
__attribute__((noinline))
#endif
static int64_t run_nbody(int64_t steps) {
    body_t b[5];
    init_bodies(b);
    for (int64_t i = 0; i < steps; i++) {
        advance_bodies(b, 0.01);
    }
    return (int64_t)llround(body_energy(b) * 1e6);
}

int main(int argc, char **argv) {
    int64_t steps = bench_parse_n(argc, argv, 5000000);
    volatile int64_t warm = run_nbody(1000);
    (void)warm;
    int64_t t0 = bench_now_ns();
    int64_t chk = run_nbody(steps);
    int64_t elapsed = bench_now_ns() - t0;
    printf("{\"elapsed_ns\":%" PRId64 ",\"ops\":%" PRId64 ",\"checksum\":%" PRId64 "}\n", elapsed, steps, chk);
    return 0;
}
