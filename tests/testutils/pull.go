package testutils

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/distribution/reference"
	"github.com/moby/moby/api/pkg/authconfig"
	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"
)

// hubMirror is Google's public cache of Docker Hub's images. It has
// the images that the container suites take from Docker Hub, under the same
// paths and tags.
const hubMirror = "mirror.gcr.io"

// pullWaits are the pauses between the attempts to pull an image.
var pullWaits = [...]time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second}

// failedPulls holds the error of each image that could not be pulled, by its
// name. The other tests of the process that need the image then fail at once.
// If each one waited, a package with many of them would exceed the time limit
// of go test.
var failedPulls sync.Map

// PulledImage returns image once Docker has it, and ends the test with the
// registry's error when it can't be pulled. Pass it the image of every
// container that a test starts from a registry.
//
// testcontainers pulls a missing image itself, but it discards an error that
// Docker reports during the download. Creating the container then fails with
// "No such image", and the cause is lost.
//
// When Docker Hub does not deliver an image, PulledImage pulls the copy in
// hubMirror and tags it with the image's own name. Docker Hub has refused a
// single CI runner on every attempt while the other runners could pull.
//
// PulledImage also pulls the image of Ryuk, the container with which
// testcontainers removes the others.
func PulledImage(t testing.TB, ctx context.Context, image string) string {
	t.Helper()
	docker, err := testcontainers.NewDockerClientWithOpts(ctx)
	if err != nil {
		t.Fatalf("connect to Docker: %v", err)
	}
	defer docker.Close()

	images := []string{image}
	if !testcontainers.ReadConfig().RyukDisabled {
		images = append(images, testcontainers.ReaperDefaultImage)
	}
	for _, name := range images {
		if err, failed := failedPulls.Load(name); failed {
			t.Fatalf("an earlier test failed to %v", err)
		}
		if err := pullMissing(ctx, docker, name, sources(name), pullWaits[:], t.Logf); err != nil {
			failedPulls.Store(name, err)
			t.Fatal(err)
		}
	}
	return image
}

// sources returns the names to pull image by, in the order to try them: its
// own name, and for an image of Docker Hub its name in hubMirror. An image
// named by its digest has only its own name, because Docker can't tag the
// copy with a digest.
func sources(image string) []string {
	names := []string{image}
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil || reference.Domain(named) != "docker.io" {
		return names
	}
	if _, digested := named.(reference.Digested); digested {
		return names
	}
	tag := reference.TagNameOnly(named).(reference.Tagged).Tag()
	return append(names, hubMirror+"/"+reference.Path(named)+":"+tag)
}

// pullMissing pulls image unless Docker has it. An attempt tries each of
// names until one can be pulled, and tags the result as image. After a failed
// attempt it waits for the next of waits and tries again.
func pullMissing(ctx context.Context, docker client.APIClient, image string, names []string, waits []time.Duration, logf func(string, ...any)) error {
	if _, err := docker.ImageInspect(ctx, image); err == nil {
		return nil
	}
	for attempt := 1; ; attempt++ {
		var failed []error
		for _, source := range names {
			err := pull(ctx, docker, source)
			if err == nil && source != image {
				_, err = docker.ImageTag(ctx, client.ImageTagOptions{Source: source, Target: image})
			}
			if err == nil {
				if len(failed) > 0 {
					logf("pulled image %s from %s: %v", image, source, errors.Join(failed...))
				}
				return nil
			}
			failed = append(failed, fmt.Errorf("from %s: %w", source, err))
		}
		err := fmt.Errorf("pull image %s, attempt %d: %w", image, attempt, errors.Join(failed...))
		if attempt > len(waits) {
			return err
		}
		logf("%v", err)
		select {
		case <-time.After(waits[attempt-1]):
		case <-ctx.Done():
			return err
		}
	}
}

// pull pulls image once, with the credentials of Docker's configuration file
// if it has any for the registry.
func pull(ctx context.Context, docker client.APIClient, image string) error {
	var options client.ImagePullOptions
	// An error means that there are no credentials, as for a public image.
	if _, auth, err := testcontainers.DockerImageAuth(ctx, image); err == nil {
		if options.RegistryAuth, err = authconfig.Encode(auth); err != nil {
			return err
		}
	}
	response, err := docker.ImagePull(ctx, image, options)
	if err != nil {
		return err
	}
	defer response.Close()
	return response.Wait(ctx)
}
