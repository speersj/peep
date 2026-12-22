package main

// notification is a desktop notification about an image, which opens the
// image when clicked.
type notification struct {
	image    string // path to the image
	thumb    string // a smaller image to show in the notification; image if empty
	clip     string // a video that a "Play clip" action opens, if not empty
	summary  string
	body     string
	category string // freedesktop.org notification category, may be empty
}
