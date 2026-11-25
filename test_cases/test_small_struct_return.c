/* Regression: 9-16 byte struct returns use RAX:RDX in SysV AMD64.
 * The single-pass backend only loaded RAX, so ret1/ret2 were garbage
 * (bell's tree_panel_return {int ret0..ret3;}, 16 bytes, picked up a
 * bogus tree_click index and hit an array-bounds crash).
 */
typedef struct { int a, b, c, d; } R;
R f(int x) { R r; r.a=x; r.b=x+1; r.c=x+2; r.d=x+3; return r; }
int main(void) {
    R r = f(10);
    if (r.a != 10) return 1;
    if (r.b != 11) return 2;
    if (r.c != 12) return 3;
    if (r.d != 13) return 4;
    return 0;
}
