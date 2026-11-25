/* SysV stack arguments occupy 8-byte slots even when the C value is
 * narrower. A 7th+ integer argument must be stored in a full slot (with
 * signed/zero extension); a 4-byte store leaves the upper half stale and
 * a callee reading long/size_t (printf %zd/%ld) sees garbage.
 *
 * The first call dirties the shared outgoing slot with a nonzero high
 * half, so the narrow store in the second call is deterministic: without
 * the wide store the old compiler printed z=0x1234567800000004. */
#include <stdio.h>

typedef struct { int x; double y; char tag; } Layout;

int main(void) {
    int i = -42;
    long l = -123456789;
    long u = 987654321;

    /* 6th integer arg is stack-passed at 0(%rsp). */
    printf("%ld %ld %ld %ld %ld %ld\n",
           1L, 2L, 3L, 4L, 5L, 0x123456789abcdef0L);

    /* Same slot: sizeof(int) is stored and then read as 8 bytes by %zd. */
    printf("int=%d long=%ld li=%li ulong=%lu size=%zu z=%zd\n",
           i, l, l, u, sizeof(Layout), sizeof(int));
    return 0;
}
