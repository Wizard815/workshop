package shop

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// Words in a request that say it wants a GPU. Case is ignored; each must
// stand as a word, so "hipster" or "cudahy" don't count.
var reNeedsGPU = regexp.MustCompile(`(?i)(^|[^a-z0-9_])(` + strings.Join([]string{
	`cuda`, `nvcc`, `nvidia-smi`, `nvidia/cuda`, `cudnn`, `tensorrt`, `cupy`,
	`rocm`, `rocm-smi`, `rocminfo`, `hipcc`, `hipify`, `rocm/[a-z]`, `hsa_override_gfx_version`,
	`torch\.cuda`, `device=.?cuda`, `\.to\(.?cuda`, `onnxruntime-gpu`, `tensorflow-gpu`, `jax\[cuda`,
	`vllm`, `xformers`, `bitsandbytes`, `comfyui`, `-ngl`, `--n-gpu-layers`, `--gpu-layers`,
	`vulkaninfo`, `clinfo`, `--gpus?`, `gpu`,
}, "|") + `)($|[^a-z0-9_])`)

// needsGPU says why a request looks like it needs a GPU, or "".
func needsGPU(sp Spec) string {
	for _, part := range []struct{ what, text string }{
		{"image", sp.Image}, {"command", sp.Command}, {"setup", sp.Setup},
		{"packages", strings.Join(sp.Packages, " ")}, {"title", sp.Title}, {"test", sp.Test},
	} {
		if m := reNeedsGPU.FindStringSubmatch(part.text); m != nil {
			return fmt.Sprintf("its %s mentions %q", part.what, m[2])
		}
	}
	return ""
}

// Lines in a failed job's log that mean it needed a GPU it didn't have.
var reGPUError = regexp.MustCompile(`(?i)(` + strings.Join([]string{
	`no cuda-capable device`, `no cuda gpus are available`, `cuda driver version is insufficient`,
	`found no nvidia driver`, `failed to initialize nvml`, `nvidia-smi: (command )?not found`,
	`cuda error: (no kernel image|no device|unknown error|initialization error)`, `cudaErrorNoDevice`,
	`torch not compiled with cuda`, `cuda is not available`, `cuda\.is_available\(\)(\s+is)?\s+false`,
	`hipErrorNoDevice`, `no hip gpus are available`, `hsa_status_error`, `rocm-smi: (command )?not found`,
	`/dev/kfd.*(no such file|not found|permission denied)`, `unable to open /dev/kfd`,
	`ggml_(cuda|vulkan|hip)_init: failed`, `no usable gpu found`, `no gpu (found|detected|available)`,
	`error_incompatible_driver`, `cl_device_not_found`, `could not find a gpu`,
}, "|") + `)`)

// gpuError gives the log line that shows a GPU was missing, or "".
func gpuError(log string) string {
	for _, line := range strings.Split(log, "\n") {
		if strings.HasPrefix(line, "== workshop:") {
			continue
		}
		if reGPUError.MatchString(line) {
			return strings.TrimSpace(firstLine(line, 160))
		}
	}
	return ""
}

// retryPending marks a run whose GPU retry is being started.
const retryPending = "(starting)"

// gpuRetryFor says whether a failed run should be tried again on the GPU
// worker, and why. Only jobs that left the GPU to Workshop, ran without
// one, weren't a retry already, and failed with a GPU error.
func (s *Shop) gpuRetryFor(r Run) (Caller, string, bool) {
	if !s.cfg.GPURetry || r.Kind != "job" || !r.AutoGPU || r.Spec.GPU != "" || r.RetryOf != "" {
		return Caller{}, "", false
	}
	c, ok := s.callerNamed(r.Caller)
	if !ok || (s.gpuWorker(c) == "" && !r.GPUPicked) {
		return Caller{}, "", false
	}
	why := gpuError(s.Tail(r.ID, 120))
	return c, why, why != ""
}

// retryOnGPU starts the failed run again on the GPU worker, or on the
// first free GPU when the worker (or the run) is auto. None free: no retry.
func (s *Shop) retryOnGPU(old Run, c Caller, why string) {
	sp := old.Spec
	sp.GPU = s.gpuWorker(c)
	if old.GPUPicked || sp.GPU == "" {
		sp.GPU = "auto"
	}
	sp.Test = ""
	if old.AutoSize {
		sp.CPUs, sp.MemoryMB, sp.ShmMB = 0, 0, 0
	}
	nr, err := s.submit(context.Background(), c, sp, old.ID, "retry after: "+why)
	s.mu.Lock()
	if o := s.runs[old.ID]; o != nil {
		if err != nil {
			o.RetriedAs = ""
			o.Note = strings.TrimSpace(o.Note + " no GPU retry: " + err.Error())
		} else {
			o.RetriedAs = nr.ID
		}
		s.save(o)
	}
	s.mu.Unlock()
	if err != nil {
		s.appendLog(old.ID, "== workshop: no GPU retry: "+err.Error()+"\n")
	} else {
		s.appendLog(old.ID, fmt.Sprintf("== workshop: this looks like it needed a GPU (%s); trying again on %s as %s\n", why, placeName(nr.Node, nr.Spec.GPU), nr.ID))
	}
}
