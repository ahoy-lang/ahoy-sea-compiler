/* Pointer-to-array declarators, casts, and indexing.
 * Regression for `char (*p)[N]` (bell's glue_runtime.h camera feed names):
 * `p[i]` must scale by N, decay to the element pointer, and `p[i][j]` must
 * read the character without loading a pointer from the array object. */
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define N 16

int main(void) {
    int cap = 3;
    char (*names)[N] = (char (*)[N])calloc((size_t)cap, N);
    if (!names) {
        return 1;
    }
    memset(names[0], 0, N);
    memset(names[1], 0, N);
    snprintf(names[0], N, "%s", "alpha");
    snprintf(names[1], N, "%s", "beta");
    names[2][0] = 'g';
    names[2][1] = 'a';
    names[2][2] = 'm';
    names[2][3] = 'm';
    names[2][4] = 'a';
    names[2][5] = '\0';

    int total = 0;
    for (int i = 0; i < cap; i++) {
        total += (int)strlen(names[i]);
        printf("%d:%s\n", i, names[i]);
    }
    printf("total=%d first=%c last=%c\n", total, names[0][0], names[2][5 - 1]);

    free(names);
    return 0;
}
