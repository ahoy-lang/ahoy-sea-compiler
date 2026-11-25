int bump(int *counter, int value) {
    *counter = *counter + 1;
    return value;
}

int main(void) {
    int calls = 0;
    int and_value = bump(&calls, 0) && bump(&calls, 1);
    if (and_value != 0 || calls != 1) return 1;

    int or_value = bump(&calls, 2) || bump(&calls, 3);
    if (or_value != 1 || calls != 2) return 2;

    int not_zero = !0;
    int not_five = !5;
    if (not_zero != 1 || not_five != 0) return 3;

    int bits = (12 & 10) | (5 ^ 3);
    if (bits != 14) return 4;

    int shifted = (3 << 4) | (32 >> 2);
    if (shifted != 56) return 5;

    int precedence = 1 | 2 && 0;
    if (precedence != 0) return 6;

    int complement = ~0;
    if (complement != -1) return 7;

    if ((0 || 1) && !0) {
        int logical_value = 1;
        if (logical_value != 1) return 8;
    }

    float zero_float = 0.0f;
    if (!zero_float && 1.0f) {
        int block_value = 5;
        if (block_value != 5) return 8;
        return 0;
    }
    return 9;
}
