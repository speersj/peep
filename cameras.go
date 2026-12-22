package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zalando/go-keyring"
)

const (
	defaultPort    = 554
	maxSavedCams   = 20
	keyringService = "peep"
)

// passChoice says what to do with a camera's password once it opens.
type passChoice int

const (
	passKeep     passChoice = iota // leave any remembered password alone
	passRemember                   // store it in the system keyring
	passForget                     // remove it from the system keyring
)

// parseHost splits "host", "host:port", "[v6addr]:port" or a bare IPv6
// address into its host and port, defaulting the port to 554.
func parseHost(s string) (string, int, error) { return parseHostDefault(s, defaultPort) }

// parseAddr is parseHost for an address that can start with tapo://, which
// sets the protocol to protoTapo and the default port to match.
func parseAddr(s string) (proto, host string, port int, err error) {
	s = strings.TrimSpace(s)
	if len(s) >= len(tapoScheme) && strings.EqualFold(s[:len(tapoScheme)], tapoScheme) {
		host, port, err = parseHostDefault(strings.TrimSuffix(s[len(tapoScheme):], "/"), tapoPort)
		return protoTapo, host, port, err
	}
	host, port, err = parseHost(s)
	return "", host, port, err
}

func parseHostDefault(s string, defPort int) (string, int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", 0, errors.New("host is empty")
	}
	host, portStr, err := net.SplitHostPort(s)
	if err != nil {
		// No port: a plain name, a bare IPv6 address, or "[v6addr]".
		if strings.Count(s, ":") == 1 && !strings.HasPrefix(s, "[") {
			return "", 0, fmt.Errorf("invalid host %q: %v", s, err)
		}
		host, portStr = strings.TrimSuffix(strings.TrimPrefix(s, "["), "]"), ""
	}
	if host == "" {
		return "", 0, fmt.Errorf("invalid host %q: missing hostname", s)
	}
	if portStr == "" {
		return host, defPort, nil
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, fmt.Errorf("invalid port %q in host %q", portStr, s)
	}
	return host, port, nil
}

// savedCamera is a camera that was opened successfully, known by its Name.
// Passwords never go in the cameras file: when RememberPassword is set, the
// password is in the system keyring under keyringService and keyringUser.
type savedCamera struct {
	Name             string    `json:"name"`
	Protocol         string    `json:"protocol,omitempty"` // as config.proto
	Host             string    `json:"host"`
	Port             int       `json:"port"`
	User             string    `json:"user,omitempty"`
	Stream           string    `json:"stream"`
	RememberPassword bool      `json:"remember_password,omitempty"`
	LastUsed         time.Time `json:"last_used"`

	Detection cameraDetection `json:"detection,omitzero"`

	// Detection used to be set per camera. These are read only to move
	// the settings to settings.json, and are not saved again.
	OldDetect bool   `json:"detect,omitempty"`
	OldQuiet  bool   `json:"quiet,omitempty"`
	OldModel  string `json:"model,omitempty"` // briefly, a choice of detection model
}

// cameraDetection is where detection looks for objects on one camera's
// video. It is set in the video window.
type cameraDetection struct {
	// Region is the part of the frame analyzed, as fractions of the
	// frame's width and height: left, top, right and bottom. Nil means the
	// whole frame.
	Region *[4]float64 `json:"region,omitempty"`
	// Zones are where objects are worth a notification. With none,
	// every object is.
	Zones []alertZone `json:"zones,omitempty"`
}

// is reports whether the camera is called name, ignoring case.
func (c savedCamera) is(name string) bool { return strings.EqualFold(c.Name, name) }

// validCameraName checks a name for a new camera, or for renaming the
// camera currently called except.
func validCameraName(name string, cams []savedCamera, except string) error {
	switch {
	case name == "":
		return errors.New("a camera name is required, e.g. frontdoor")
	case strings.HasPrefix(name, "-"):
		return errors.New("camera names can't start with '-'")
	}
	for _, c := range cams {
		if c.is(name) && !c.is(except) {
			return fmt.Errorf("a camera named %q already exists", c.Name)
		}
	}
	return nil
}

// addr renders [tapo://]host[:port] in the form parseAddr accepts, leaving
// out the default port.
func (c savedCamera) addr() string {
	scheme, defPort := "", defaultPort
	if c.Protocol == protoTapo {
		scheme, defPort = tapoScheme, tapoPort
	}
	if c.Port != defPort || strings.Contains(c.Host, ":") {
		return scheme + net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
	}
	return scheme + c.Host
}

// addrOrEmpty is addr, or "" for a camera with no host yet.
func (c savedCamera) addrOrEmpty() string {
	if c.Host == "" {
		return ""
	}
	return c.addr()
}

// label renders the camera's connection as [user@]host[:port]/stream, or
// tapo://host[:port]/stream, as the user of Tapo cameras is always the same.
func (c savedCamera) label() string {
	addr := c.addr()
	if c.User != "" && c.Protocol != protoTapo {
		addr = c.User + "@" + addr
	}
	return addr + "/" + strings.TrimPrefix(c.Stream, "/")
}

// keyringUser is the account name the camera's password is stored under. It
// is the connection rather than the name, so renaming keeps the password.
func (c savedCamera) keyringUser() string { return c.label() }

// storedPassword fetches the camera's password from the system keyring.
func (c savedCamera) storedPassword() (string, error) {
	return keyring.Get(keyringService, c.keyringUser())
}

// dropPassword removes the camera's password from the system keyring.
func (c savedCamera) dropPassword() error {
	err := keyring.Delete(keyringService, c.keyringUser())
	if errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	return err
}

func (c savedCamera) config(base config) config {
	base.camera, base.proto, base.host, base.port, base.user, base.stream = c.Name, c.Protocol, c.Host, c.Port, c.User, c.Stream
	return base
}

func cameraFromConfig(cfg config) savedCamera {
	return savedCamera{Name: cfg.camera, Protocol: cfg.proto, Host: cfg.host, Port: cfg.port, User: cfg.user, Stream: cfg.stream}
}

// camerasPath is where previously opened cameras are remembered.
func camerasPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "peep", "cameras.json"), nil
}

// loadCameras reads the saved cameras, most recently used first. A missing
// file is not an error.
func loadCameras(path string) ([]savedCamera, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cams []savedCamera
	if err := json.Unmarshal(b, &cams); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	migrateCameras(cams)
	return cams, nil
}

// migrateCameras upgrades entries saved by older versions: those from
// before cameras had names, when "name" held the stream path, are named
// after their host, and a detection model chosen while there was a choice
// means detection was on.
func migrateCameras(cams []savedCamera) {
	for i := range cams {
		if cams[i].OldModel != "" {
			cams[i].OldDetect, cams[i].OldModel = true, ""
		}
		if cams[i].Stream != "" || cams[i].Name == "" {
			continue
		}
		cams[i].Stream, cams[i].Name = cams[i].Name, ""
		name := cams[i].Host
		for n := 2; validCameraName(name, cams, "") != nil; n++ {
			name = fmt.Sprintf("%s-%d", cams[i].Host, n)
		}
		cams[i].Name = name
	}
}

// saveCameras atomically replaces the saved camera list.
func saveCameras(path string, cams []savedCamera) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	cams = slices.Clone(cams)
	for i := range cams {
		cams[i].OldDetect, cams[i].OldQuiet, cams[i].OldModel = false, false, ""
	}
	b, err := json.MarshalIndent(cams, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".cameras-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// rememberCamera moves cam to the front of cams, replacing the camera of the
// same name, or the one called replaces when it was renamed, and trims the
// list to maxSavedCams.
func rememberCamera(cams []savedCamera, cam savedCamera, replaces string) []savedCamera {
	out := []savedCamera{cam}
	for _, c := range cams {
		if !c.is(cam.Name) && !(replaces != "" && c.is(replaces)) && len(out) < maxSavedCams {
			out = append(out, c)
		}
	}
	return out
}

// forgetCamera removes the camera called name from cams.
func forgetCamera(cams []savedCamera, name string) []savedCamera {
	var out []savedCamera
	for _, c := range cams {
		if !c.is(name) {
			out = append(out, c)
		}
	}
	return out
}

// findCamera returns the camera called name, if any.
func findCamera(cams []savedCamera, name string) (savedCamera, bool) {
	for _, c := range cams {
		if c.is(name) {
			return c, true
		}
	}
	return savedCamera{}, false
}

// recordOpened remembers cfg as the most recently opened camera, storing or
// dropping its password in the system keyring as cfg.passChoice asks.
func recordOpened(cfg config) error {
	path, err := camerasPath()
	if err != nil {
		return err
	}
	cams, err := loadCameras(path)
	if err != nil {
		return err
	}
	cam := cameraFromConfig(cfg)
	cam.LastUsed = time.Now()
	prevName := cfg.replaces
	if prevName == "" {
		prevName = cam.Name
	}
	var keyErr error
	prev, ok := findCamera(cams, prevName)
	if ok {
		cam.Detection = prev.Detection
	}
	if ok && prev.RememberPassword {
		if prev.keyringUser() == cam.keyringUser() {
			cam.RememberPassword = true
		} else if err := prev.dropPassword(); err != nil {
			// The connection changed, so the old password no longer applies.
			keyErr = fmt.Errorf("removing old password from keyring: %w", err)
		}
	}
	switch {
	case cfg.passChoice == passRemember && cfg.user != "":
		if err := keyring.Set(keyringService, cam.keyringUser(), cfg.pass); err == nil {
			cam.RememberPassword = true
		} else {
			keyErr = errors.Join(keyErr, fmt.Errorf("saving password to keyring: %w", err))
		}
	case cfg.passChoice == passForget && cam.RememberPassword:
		if err := cam.dropPassword(); err == nil {
			cam.RememberPassword = false
		} else {
			keyErr = errors.Join(keyErr, fmt.Errorf("removing password from keyring: %w", err))
		}
	}
	return errors.Join(keyErr, saveCameras(path, rememberCamera(cams, cam, cfg.replaces)))
}

// cameraDetectionFor returns the detection settings of the camera called
// name, reporting problems on stderr.
func cameraDetectionFor(name string) cameraDetection {
	path, err := camerasPath()
	if err == nil {
		var cams []savedCamera
		if cams, err = loadCameras(path); err == nil {
			cam, _ := findCamera(cams, name)
			return cam.Detection
		}
	}
	fmt.Fprintf(os.Stderr, "peep: reading detection settings: %v\n", err)
	return cameraDetection{}
}

// saveCameraDetection changes the detection settings of the camera called
// name, keeping its place in the list.
func saveCameraDetection(name string, det cameraDetection) error {
	path, err := camerasPath()
	if err != nil {
		return err
	}
	cams, err := loadCameras(path)
	if err != nil {
		return err
	}
	for i := range cams {
		if cams[i].is(name) {
			cams[i].Detection = det
			return saveCameras(path, cams)
		}
	}
	return fmt.Errorf("no saved camera called %q", name)
}
