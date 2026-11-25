#include <pthread.h>
#include <stdlib.h>

/* Regression test for the pthread-key TLS bridge sea uses for Ahoy arenas:
   the worker's slot must be independent from the main thread's slot. */

typedef struct { int value; } Slot;

static pthread_key_t key;
static pthread_once_t once = PTHREAD_ONCE_INIT;

static void key_init(void) {
    pthread_key_create(&key, 0);
}

static int* slot(void) {
    Slot* s;
    pthread_once(&once, key_init);
    s = (Slot*)pthread_getspecific(key);
    if (s == 0) {
        s = (Slot*)calloc(1, sizeof(Slot));
        pthread_setspecific(key, s);
    }
    return &s->value;
}

static void* worker(void* arg) {
    int* v = slot();
    (void)arg;
    *v = 7;
    return 0;
}

int main(void) {
    pthread_t t;
    int* v;
    pthread_create(&t, 0, worker, 0);
    pthread_join(t, 0);
    v = slot();
    if (*v != 0) return 2;   /* worker leaked into the main thread */
    *v = 9;
    return *v == 9 ? 0 : 3;
}
