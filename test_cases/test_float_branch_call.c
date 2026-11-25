#include <stdio.h>

// Regression: a double returned from a call lands in xmm0, and the
// truthiness/branch code used to allocate its zero comparator from the
// same round-robin scratch (xmm0), zeroing the value before the compare.
// Every `if (call_double() && ...)`, `if (!call_double())`, and
// `while (call_double())` then evaluated false. Gridstone hit this on
// `if (hashMapGetDouble(game_state,"turn_ended") &&
//  !hashMapGetDouble(game_state,"is_player_turn"))`, so the enemy never
// placed its opening cards.
double get_turn_ended(void) { return 1.0; }
double get_is_player_turn(void) { return 0.0; }
double get_zero(void) { return 0.0; }
double get_nonzero(void) { return 2.5; }

int main(void) {
    int ok = 1;

    if (get_turn_ended() && !get_is_player_turn()) {
        /* expected: taken */
    } else {
        printf("FAIL: && of call results\n");
        ok = 0;
    }

    if (!get_zero()) {
        /* expected: taken */
    } else {
        printf("FAIL: ! of zero call\n");
        ok = 0;
    }

    if (get_nonzero()) {
        /* expected: taken */
    } else {
        printf("FAIL: nonzero call truthiness\n");
        ok = 0;
    }

    if (get_zero()) {
        printf("FAIL: zero call truthiness\n");
        ok = 0;
    }

    /* negation of a call result (exArithUnary float path) */
    double n = -get_nonzero();
    if (n == -2.5) {
        /* expected */
    } else {
        printf("FAIL: unary minus on call result (%f)\n", n);
        ok = 0;
    }

    if (ok) {
        printf("OK\n");
        return 0;
    }
    return 1;
}
