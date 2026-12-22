//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// OpenVINO runs the model on Intel GPUs, including integrated ones, which
// leaves the CPU free. Its C library is loaded at runtime, like ONNX
// Runtime and SDL, so peep runs without it.

const (
	ovLibrary = "libopenvino_c.so"
	ovF32     = 4 // ov_element_type_e F32
)

// ovAPI holds the OpenVINO C functions peep uses.
type ovAPI struct {
	coreCreate           func(core *uintptr) int32
	coreFree             func(core uintptr)
	coreReadModel        func(core uintptr, model, bin *byte, out *uintptr) int32
	modelReshape         func(model uintptr, names **byte, shapes *ovPartialShape, n uintptr) int32
	modelFree            func(model uintptr)
	compileModel         func(core, model uintptr, device *byte, nArgs uintptr, out *uintptr, k1, v1, k2, v2, k3, v3 *byte) int32
	compiledFree         func(compiled uintptr)
	createInferRequest   func(compiled uintptr, out *uintptr) int32
	inferRequestFree     func(req uintptr)
	infer                func(req uintptr) int32
	getTensor            func(req uintptr, name *byte, out *uintptr) int32
	tensorData           func(t uintptr, data *unsafe.Pointer) int32
	tensorGetShape       func(t uintptr, shape *ovShape) int32
	shapeFree            func(shape *ovShape) int32
	tensorFree           func(t uintptr)
	getLastErrMsg        func() *byte
	availableDevices     func(core uintptr, devs *ovDevices) int32
	availableDevicesFree func(devs *ovDevices)
}

// The C structs, laid out as in OpenVINO's headers.
type (
	ovDimension    struct{ min, max int64 }
	ovPartialShape struct {
		rank ovDimension
		dims *ovDimension
	}
	ovShape struct {
		rank int64
		dims *int64
	}
	ovDevices struct {
		devices **byte
		size    uintptr
	}
)

var (
	ovOnce sync.Once
	ov     *ovAPI
	ovErr  error
)

// loadOpenVINO loads the OpenVINO C library once.
func loadOpenVINO() (*ovAPI, error) {
	ovOnce.Do(func() {
		lib, err := purego.Dlopen(ovLibrary, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			ovErr = fmt.Errorf("loading OpenVINO (is it installed?): %w", err)
			return
		}
		a := &ovAPI{}
		for name, fn := range map[string]any{
			"ov_core_create":                         &a.coreCreate,
			"ov_core_free":                           &a.coreFree,
			"ov_core_read_model":                     &a.coreReadModel,
			"ov_model_reshape":                       &a.modelReshape,
			"ov_model_free":                          &a.modelFree,
			"ov_core_compile_model":                  &a.compileModel,
			"ov_compiled_model_free":                 &a.compiledFree,
			"ov_compiled_model_create_infer_request": &a.createInferRequest,
			"ov_infer_request_free":                  &a.inferRequestFree,
			"ov_infer_request_infer":                 &a.infer,
			"ov_infer_request_get_tensor":            &a.getTensor,
			"ov_tensor_data":                         &a.tensorData,
			"ov_tensor_get_shape":                    &a.tensorGetShape,
			"ov_shape_free":                          &a.shapeFree,
			"ov_tensor_free":                         &a.tensorFree,
			"ov_get_last_err_msg":                    &a.getLastErrMsg,
			"ov_core_get_available_devices":          &a.availableDevices,
			"ov_available_devices_free":              &a.availableDevicesFree,
		} {
			sym, err := purego.Dlsym(lib, name)
			if err != nil {
				ovErr = fmt.Errorf("OpenVINO has no %s: %w", name, err)
				return
			}
			purego.RegisterFunc(fn, sym)
		}
		ov = a
	})
	return ov, ovErr
}

// check turns an OpenVINO status into an error.
func (a *ovAPI) check(what string, status int32) error {
	if status == 0 {
		return nil
	}
	msg := goString(a.getLastErrMsg())
	if msg == "" {
		msg = fmt.Sprintf("status %d", status)
	}
	return fmt.Errorf("OpenVINO %s: %s", what, msg)
}

// cstr makes a NUL-terminated copy of s.
func cstr(s string) *byte {
	b := append([]byte(s), 0)
	return &b[0]
}

// goString copies a NUL-terminated C string.
func goString(p *byte) string {
	if p == nil {
		return ""
	}
	var b []byte
	for ptr := unsafe.Pointer(p); *(*byte)(ptr) != 0; ptr = unsafe.Add(ptr, 1) {
		b = append(b, *(*byte)(ptr))
	}
	return string(b)
}

// ovCore is an OpenVINO runtime with the detection model read.
type ovCore struct {
	api   *ovAPI
	core  uintptr
	model uintptr
	mu    sync.Mutex // the model is reshaped for each compilation
}

// newOVCore reads the model at path.
func newOVCore(path string) (*ovCore, error) {
	a, err := loadOpenVINO()
	if err != nil {
		return nil, err
	}
	c := &ovCore{api: a}
	if err := a.check("creating core", a.coreCreate(&c.core)); err != nil {
		return nil, err
	}
	if err := a.check("reading "+path, a.coreReadModel(c.core, cstr(path), nil, &c.model)); err != nil {
		c.close()
		return nil, err
	}
	return c, nil
}

func (c *ovCore) close() {
	if c.model != 0 {
		c.api.modelFree(c.model)
	}
	if c.core != 0 {
		c.api.coreFree(c.core)
	}
}

// devices lists the devices OpenVINO can use, such as CPU and GPU.
func (c *ovCore) devices() ([]string, error) {
	var d ovDevices
	if err := c.api.check("listing devices", c.api.availableDevices(c.core, &d)); err != nil {
		return nil, err
	}
	defer c.api.availableDevicesFree(&d)
	names := unsafe.Slice(d.devices, d.size)
	var out []string
	for _, n := range names {
		out = append(out, goString(n))
	}
	return out, nil
}

// ovNet is the model compiled for one input size on one device, with a
// request to run it.
type ovNet struct {
	api      *ovAPI
	compiled uintptr
	req      uintptr
	w, h     int
}

// compile compiles the model for h×w input on device, optimized for
// latency, keeping compiled kernels in cacheDir if it is not empty.
//
// On the GPU, the queue is throttled: otherwise the driver spins a CPU
// core for as long as the GPU runs, which took as much CPU as running the
// model on the CPU. Throttled, a 704×736 tile took ~200ms on a UHD 770 and
// ~10ms of CPU.
func (c *ovCore) compile(device string, h, w int, cacheDir string) (*ovNet, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := c.api
	dims := []ovDimension{{1, 1}, {3, 3}, {int64(h), int64(h)}, {int64(w), int64(w)}}
	shape := ovPartialShape{rank: ovDimension{4, 4}, dims: &dims[0]}
	name := cstr("pixel_values")
	if err := a.check("reshaping model", a.modelReshape(c.model, &name, &shape, 1)); err != nil {
		return nil, err
	}
	n := &ovNet{api: a, w: w, h: h}
	// The properties are C variadic arguments: key, value pairs.
	props := []*byte{cstr("PERFORMANCE_HINT"), cstr("LATENCY")}
	if device == "GPU" {
		props = append(props, cstr("GPU_QUEUE_THROTTLE"), cstr("LOW"))
	}
	if cacheDir != "" {
		props = append(props, cstr("CACHE_DIR"), cstr(cacheDir))
	}
	nArgs := uintptr(len(props))
	props = append(props, make([]*byte, 6-len(props))...)
	err := a.check("compiling for "+device, a.compileModel(c.core, c.model, cstr(device), nArgs, &n.compiled,
		props[0], props[1], props[2], props[3], props[4], props[5]))
	if err != nil {
		return nil, err
	}
	if err := a.check("creating request", a.createInferRequest(n.compiled, &n.req)); err != nil {
		n.close()
		return nil, err
	}
	return n, nil
}

func (n *ovNet) close() {
	if n.req != 0 {
		n.api.inferRequestFree(n.req)
	}
	if n.compiled != 0 {
		n.api.compiledFree(n.compiled)
	}
}

// run runs the model on input, RGB planes of n.h×n.w, and returns its
// logits and boxes.
func (n *ovNet) run(input []float32) (logits, boxes []float32, err error) {
	a := n.api
	if len(input) != 3*n.w*n.h {
		return nil, nil, errors.New("OpenVINO: input of the wrong size")
	}
	in, err := n.tensor("pixel_values")
	if err != nil {
		return nil, nil, err
	}
	copy(in, input)
	if err := a.check("inference", a.infer(n.req)); err != nil {
		return nil, nil, err
	}
	if logits, err = n.tensor("logits"); err != nil {
		return nil, nil, err
	}
	if boxes, err = n.tensor("pred_boxes"); err != nil {
		return nil, nil, err
	}
	// Copied, as the request reuses its buffers.
	return append([]float32(nil), logits...), append([]float32(nil), boxes...), nil
}

// tensor returns the data of the request's tensor called name, which
// belongs to OpenVINO and stays valid while the request does.
func (n *ovNet) tensor(name string) ([]float32, error) {
	a := n.api
	var t uintptr
	if err := a.check("getting "+name, a.getTensor(n.req, cstr(name), &t)); err != nil {
		return nil, err
	}
	defer a.tensorFree(t)
	var shape ovShape
	if err := a.check("getting the shape of "+name, a.tensorGetShape(t, &shape)); err != nil {
		return nil, err
	}
	size := 1
	for _, d := range unsafe.Slice(shape.dims, shape.rank) {
		size *= int(d)
	}
	a.shapeFree(&shape)
	var data unsafe.Pointer
	if err := a.check("getting the data of "+name, a.tensorData(t, &data)); err != nil {
		return nil, err
	}
	return unsafe.Slice((*float32)(data), size), nil
}

// ovEngine runs the model on an Intel GPU with OpenVINO. The model is
// compiled for each tile size, on first use or up front; compiled kernels
// are cached, so later starts are quicker. Tiles run one at a time, as the
// GPU runs one at a time anyway.
type ovEngine struct {
	core     *ovCore
	cacheDir string
	mu       sync.Mutex
	nets     map[[2]int]*ovNet
}

// newOVEngine loads the model at modelPath for the GPU and compiles it for
// tiles, which checks that the GPU can run it.
func newOVEngine(modelPath string, tiles []tile) (engine, error) {
	c, err := newOVCore(modelPath)
	if err != nil {
		return nil, err
	}
	devs, err := c.devices()
	if err == nil && !slices.Contains(devs, "GPU") {
		err = fmt.Errorf("OpenVINO found no GPU (devices: %v; is its GPU plugin installed?)", devs)
	}
	if err != nil {
		c.close()
		return nil, err
	}
	e := &ovEngine{core: c, nets: map[[2]int]*ovNet{}}
	if dir, err := os.UserCacheDir(); err == nil {
		e.cacheDir = filepath.Join(dir, "peep", "openvino")
		if os.MkdirAll(e.cacheDir, 0o700) != nil {
			e.cacheDir = ""
		}
	}
	for _, t := range tiles {
		if _, err := e.net(t.w, t.h); err != nil {
			e.close()
			return nil, err
		}
	}
	return e, nil
}

func (e *ovEngine) parallel() int { return 1 }
func (e *ovEngine) name() string  { return "GPU" }

func (e *ovEngine) close() {
	for _, n := range e.nets {
		n.close()
	}
	e.core.close()
}

// net returns the model compiled for w×h input. e.mu must be held, or e
// not yet in use.
func (e *ovEngine) net(w, h int) (*ovNet, error) {
	if n := e.nets[[2]int{w, h}]; n != nil {
		return n, nil
	}
	n, err := e.core.compile("GPU", h, w, e.cacheDir)
	if err != nil {
		return nil, err
	}
	e.nets[[2]int{w, h}] = n
	return n, nil
}

func (e *ovEngine) run(input []float32, w, h int) (logits, boxes []float32, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	n, err := e.net(w, h)
	if err != nil {
		return nil, nil, err
	}
	return n.run(input)
}
