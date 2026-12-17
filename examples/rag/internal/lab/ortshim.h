#ifndef ORTSHIM_H
#define ORTSHIM_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef struct OrtShim OrtShim;

OrtShim *ortshim_create(const char *model_path, char *err, size_t err_cap);
void ortshim_destroy(OrtShim *shim);
int ortshim_run(OrtShim *shim, const int64_t *input_ids,
                const int64_t *attention_mask, const int64_t *token_type_ids,
                int64_t batch_size, int64_t seq_len, float *out,
                int64_t out_cap, int64_t *out_len, char *err, size_t err_cap);

#ifdef __cplusplus
}
#endif

#endif
