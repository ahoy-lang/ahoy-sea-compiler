/* Multi-dimensional array members: text[l] must decay to the address of
 * the l-th row, not load its first element. Bell's localization table
 * (glue_loc.h AhoyLocRow.text[LANGS][512]) hit this as a null memcpy. */
#include <stdio.h>
#include <string.h>

#define LANGS 8

typedef struct {
    char key[256];
    char text[LANGS][512];
    int has[LANGS];
} Row;

Row rows[4];

static int row_set(int r, int l, const char *s) {
    size_t n = strlen(s);
    if (n > 511) n = 511;
    memcpy(rows[r].text[l], s, n);
    rows[r].text[l][n] = '\0';
    rows[r].has[l] = (n > 0);
    return (int)n;
}

int main(void) {
    memset(rows, 0, sizeof(rows));
    row_set(1, 2, "hello");
    row_set(0, 0, "world");
    printf("%s %s %d %d\n",
           rows[1].text[2], rows[0].text[0],
           rows[1].has[2], rows[0].has[0]);
    char *p = rows[1].text[2];
    printf("%s %c\n", p, rows[1].text[2][1]);
    return 0;
}
