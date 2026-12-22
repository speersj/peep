package main

import (
	"context"
	"fmt"
	"os"

	ort "github.com/shota3506/onnxruntime-purego/onnxruntime"
)

// engine runs the detection model on one tile's input, RGB planes of
// h×w, returning D-FINE's class logits and boxes.
type engine interface {
	run(input []float32, w, h int) (logits, boxes []float32, err error)
	parallel() int // how many runs may happen at once
	name() string  // for messages, e.g. "GPU"
	close()
}

// newEngine loads the model at modelPath for device, "cpu", "gpu" or
// "auto", which is the GPU where OpenVINO can use one and the CPU
// otherwise. A GPU engine is compiled for tiles up front.
func newEngine(device, modelPath string, tiles []tile) (engine, error) {
	switch device {
	case "cpu":
		return newORTEngine(modelPath)
	case "gpu":
		return newOVEngine(modelPath, tiles)
	}
	e, err := newOVEngine(modelPath, tiles)
	if err == nil {
		return e, nil
	}
	fmt.Fprintf(os.Stderr, "peep: detecting on the CPU, as the GPU can't be used: %v\n", err)
	return newORTEngine(modelPath)
}

// ortEngine runs the model on the CPU with ONNX Runtime. Each run uses one
// thread, because ONNX Runtime's worker threads spin while idle and the
// binding cannot turn that off: 4 threads ran a model in ~70ms but used
// over 3 cores; 1 thread takes ~330ms on under 1 core. Instead, tiles are
// run at the same time, each on its own thread, through one session, which
// is safe to use concurrently.
type ortEngine struct {
	rt   *ort.Runtime
	env  *ort.Env
	sess *ort.Session
}

func newORTEngine(modelPath string) (*ortEngine, error) {
	rt, err := ort.NewRuntime("", ortAPIVersion)
	if err != nil {
		return nil, fmt.Errorf("loading ONNX Runtime (is it installed?): %w", err)
	}
	e := &ortEngine{rt: rt}
	if e.env, err = rt.NewEnv("peep", ort.LoggingLevelWarning); err != nil {
		e.close()
		return nil, err
	}
	if e.sess, err = rt.NewSession(e.env, modelPath, &ort.SessionOptions{IntraOpNumThreads: 1}); err != nil {
		e.close()
		return nil, fmt.Errorf("loading %s: %w", modelPath, err)
	}
	return e, nil
}

func (e *ortEngine) parallel() int { return maxParallel }
func (e *ortEngine) name() string  { return "CPU" }

func (e *ortEngine) close() {
	if e.sess != nil {
		e.sess.Close()
	}
	if e.env != nil {
		e.env.Close()
	}
	e.rt.Close()
}

func (e *ortEngine) run(input []float32, w, h int) (logits, boxes []float32, err error) {
	in, err := ort.NewTensorValue(e.rt, input, []int64{1, 3, int64(h), int64(w)})
	if err != nil {
		return nil, nil, err
	}
	defer in.Close()
	outs, err := e.sess.Run(context.Background(), map[string]*ort.Value{e.sess.InputNames()[0]: in})
	if err != nil {
		return nil, nil, err
	}
	for _, v := range outs {
		defer v.Close()
	}
	if logits, err = e.output(outs, "logits", int64(len(cocoNames))); err != nil {
		return nil, nil, err
	}
	if boxes, err = e.output(outs, "pred_boxes", 4); err != nil {
		return nil, nil, err
	}
	return logits, boxes, nil
}

// output copies the model's output called name, checking it has the given
// number of values in its last dimension.
func (e *ortEngine) output(outs map[string]*ort.Value, name string, last int64) ([]float32, error) {
	v, ok := outs[name]
	if !ok {
		return nil, fmt.Errorf("model has no output %q (has %v)", name, e.sess.OutputNames())
	}
	out, shape, err := ort.GetTensorData[float32](v)
	if err != nil {
		return nil, err
	}
	if len(shape) != 3 || shape[2] != last {
		return nil, fmt.Errorf("unexpected shape %v for model output %q", shape, name)
	}
	return append([]float32(nil), out...), nil // the value is freed after the run
}
