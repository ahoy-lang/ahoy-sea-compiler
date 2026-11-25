/* Regression: C array parameters must decay to pointers at the ABI level.
 * `float vp[16]` is `float *vp`, `Plane out[6]` is `Plane *out`.
 * The sea compiler used to keep the element type, so the callee read
 * xmm registers while the caller passed GP pointer regs -> SIGSEGV at
 * the first out[i] store (bell's ahoy_frustum_from_view_proj). */
#include <stdio.h>

typedef struct { float nx, ny, nz, d; } Plane;

static void fill_planes(float vp[16], Plane out[6]) {
    int i;
    for (i = 0; i < 6; i++) {
        out[i].nx = vp[0] + vp[i];
        out[i].d = vp[15];
    }
}

/* integer array param decays to a GP-register pointer too */
static int sum_ints(int a[4]) {
    return a[0] + a[1] + a[2] + a[3];
}

int main(void) {
    float vp[16];
    Plane planes[6];
    int ints[4] = {1, 2, 3, 4};
    int i;
    for (i = 0; i < 16; i++) vp[i] = (float)i;
    fill_planes(vp, planes);
    if (planes[0].nx != 0.0f) return 1;
    if (planes[1].nx != 1.0f) return 2;
    if (planes[5].nx != 5.0f) return 3;
    if (planes[0].d != 15.0f) return 4;
    if (sum_ints(ints) != 10) return 5;
    return 0;
}
