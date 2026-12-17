#include "ortshim.h"

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "onnxruntime_c_api.h"

struct OrtShim {
  const OrtApi *api;
  OrtEnv *env;
  OrtSessionOptions *opts;
  OrtSession *session;
  OrtMemoryInfo *mem;
};

static void set_err(char *err, size_t cap, const char *msg) {
  if (cap == 0) {
    return;
  }
  if (msg == NULL) {
    msg = "onnxruntime error";
  }
  snprintf(err, cap, "%s", msg);
}

static int check_status(const OrtApi *api, OrtStatus *status, char *err,
                        size_t cap) {
  if (status == NULL) {
    return 0;
  }
  const char *message = api->GetErrorMessage(status);
  set_err(err, cap, message);
  api->ReleaseStatus(status);
  return -1;
}

OrtShim *ortshim_create(const char *model_path, char *err, size_t err_cap) {
  if (model_path == NULL || model_path[0] == '\0') {
    set_err(err, err_cap, "model path is required");
    return NULL;
  }
  const OrtApi *api = OrtGetApiBase()->GetApi(ORT_API_VERSION);
  if (api == NULL) {
    set_err(err, err_cap, "onnxruntime API version is unavailable");
    return NULL;
  }
  OrtShim *shim = (OrtShim *)calloc(1, sizeof(OrtShim));
  if (shim == NULL) {
    set_err(err, err_cap, "out of memory");
    return NULL;
  }
  shim->api = api;
  if (check_status(api,
                   api->CreateEnv(ORT_LOGGING_LEVEL_WARNING, "rag", &shim->env),
                   err, err_cap) != 0) {
    ortshim_destroy(shim);
    return NULL;
  }
  api->DisableTelemetryEvents(shim->env);
  if (check_status(api, api->CreateSessionOptions(&shim->opts), err, err_cap) !=
      0) {
    ortshim_destroy(shim);
    return NULL;
  }
  api->SetIntraOpNumThreads(shim->opts, 8);
  api->SetInterOpNumThreads(shim->opts, 1);
  api->SetSessionGraphOptimizationLevel(shim->opts, ORT_ENABLE_ALL);
  api->SetSessionExecutionMode(shim->opts, ORT_SEQUENTIAL);
  if (check_status(
          api,
          api->CreateSession(shim->env, model_path, shim->opts, &shim->session),
          err, err_cap) != 0) {
    ortshim_destroy(shim);
    return NULL;
  }
  if (check_status(api,
                   api->CreateCpuMemoryInfo(OrtArenaAllocator,
                                            OrtMemTypeDefault, &shim->mem),
                   err, err_cap) != 0) {
    ortshim_destroy(shim);
    return NULL;
  }
  return shim;
}

void ortshim_destroy(OrtShim *shim) {
  if (shim == NULL) {
    return;
  }
  const OrtApi *api = shim->api;
  if (api != NULL) {
    if (shim->mem != NULL) {
      api->ReleaseMemoryInfo(shim->mem);
    }
    if (shim->session != NULL) {
      api->ReleaseSession(shim->session);
    }
    if (shim->opts != NULL) {
      api->ReleaseSessionOptions(shim->opts);
    }
    if (shim->env != NULL) {
      api->ReleaseEnv(shim->env);
    }
  }
  free(shim);
}

int ortshim_run(OrtShim *shim, const int64_t *input_ids,
                const int64_t *attention_mask, const int64_t *token_type_ids,
                int64_t batch_size, int64_t seq_len, float *out,
                int64_t out_cap, int64_t *out_len, char *err, size_t err_cap) {
  if (shim == NULL || shim->api == NULL || shim->session == NULL) {
    set_err(err, err_cap, "session is not initialized");
    return -1;
  }
  if (batch_size <= 0 || seq_len <= 0) {
    set_err(err, err_cap, "batch and sequence length must be positive");
    return -1;
  }
  const OrtApi *api = shim->api;
  int64_t shape[2] = {batch_size, seq_len};
  size_t bytes = (size_t)batch_size * (size_t)seq_len * sizeof(int64_t);

  OrtValue *ids = NULL;
  OrtValue *mask = NULL;
  OrtValue *types = NULL;
  OrtValue *output = NULL;
  OrtTensorTypeAndShapeInfo *info = NULL;
  int rc = -1;

  if (check_status(api,
                   api->CreateTensorWithDataAsOrtValue(
                       shim->mem, (void *)input_ids, bytes, shape, 2,
                       ONNX_TENSOR_ELEMENT_DATA_TYPE_INT64, &ids),
                   err, err_cap) != 0) {
    goto done;
  }
  if (check_status(api,
                   api->CreateTensorWithDataAsOrtValue(
                       shim->mem, (void *)attention_mask, bytes, shape, 2,
                       ONNX_TENSOR_ELEMENT_DATA_TYPE_INT64, &mask),
                   err, err_cap) != 0) {
    goto done;
  }
  if (check_status(api,
                   api->CreateTensorWithDataAsOrtValue(
                       shim->mem, (void *)token_type_ids, bytes, shape, 2,
                       ONNX_TENSOR_ELEMENT_DATA_TYPE_INT64, &types),
                   err, err_cap) != 0) {
    goto done;
  }

  const char *input_names[3] = {"input_ids", "attention_mask",
                                "token_type_ids"};
  const OrtValue *inputs[3] = {ids, mask, types};
  const char *output_names[1] = {"last_hidden_state"};
  OrtValue *outputs[1] = {NULL};

  if (check_status(api,
                   api->Run(shim->session, NULL, input_names, inputs, 3,
                            output_names, 1, outputs),
                   err, err_cap) != 0) {
    goto done;
  }
  output = outputs[0];
  if (output == NULL) {
    set_err(err, err_cap, "model returned no output");
    goto done;
  }
  if (check_status(api, api->GetTensorTypeAndShape(output, &info), err,
                   err_cap) != 0) {
    goto done;
  }
  size_t ndim = 0;
  if (check_status(api, api->GetDimensionsCount(info, &ndim), err, err_cap) !=
      0) {
    goto done;
  }
  if (ndim != 3) {
    set_err(err, err_cap, "output rank is not 3");
    goto done;
  }
  int64_t dims[3] = {0, 0, 0};
  if (check_status(api, api->GetDimensions(info, dims, ndim), err, err_cap) !=
      0) {
    goto done;
  }
  if (dims[0] != batch_size || dims[1] != seq_len || dims[2] <= 0) {
    set_err(err, err_cap, "unexpected output shape");
    goto done;
  }
  size_t elems = 0;
  if (check_status(api, api->GetTensorShapeElementCount(info, &elems), err,
                   err_cap) != 0) {
    goto done;
  }
  if ((int64_t)elems > out_cap) {
    set_err(err, err_cap, "output buffer is too small");
    goto done;
  }
  void *data = NULL;
  if (check_status(api, api->GetTensorMutableData(output, &data), err,
                   err_cap) != 0) {
    goto done;
  }
  memcpy(out, data, elems * sizeof(float));
  *out_len = (int64_t)elems;
  rc = 0;

done:
  if (info != NULL) {
    api->ReleaseTensorTypeAndShapeInfo(info);
  }
  if (output != NULL) {
    api->ReleaseValue(output);
  }
  if (types != NULL) {
    api->ReleaseValue(types);
  }
  if (mask != NULL) {
    api->ReleaseValue(mask);
  }
  if (ids != NULL) {
    api->ReleaseValue(ids);
  }
  return rc;
}
