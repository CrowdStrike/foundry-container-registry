package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	falconapi "syncimages/falcon"
	"syncimages/registry"
	"syncimages/version"

	fdk "github.com/CrowdStrike/foundry-fn-go"
	"github.com/Masterminds/semver"
	"github.com/crowdstrike/gofalcon/falcon"
	"github.com/crowdstrike/gofalcon/falcon/client"
)

type ImageList struct {
	Updated    time.Time `json:"updated"`
	DurationMs int64     `json:"duration"`
	Images     []Image   `json:"images"`
}

type Image struct {
	Name               string `json:"name"`
	Description        string `json:"description"`
	Registry           string `json:"registry"`
	Repository         string `json:"repository"`
	RegionedRepository string `json:"regionedRepository,omitempty"`
	LatestTag          string `json:"latest"`
	LatestDigest       string `json:"digest"`
	Tags               []Tag  `json:"tags"`
}

type Tag struct {
	Name       string   `json:"name"`
	Digest     string   `json:"digest"`
	Arch       []string `json:"arch"`
	Repository string   `json:"repository"`
	Regioned   bool     `json:"regioned"`
}

// sensorImage describes a logical container image in the CrowdStrike registry.
// CrowdStrike images used to be published to a region-specific repository and are
// now published to a single regionless repository, so an image can be backed by
// both a regionless and a legacy regioned repository.
type sensorImage struct {
	// sensorType is the current sensor type used to build the image URI.
	sensorType falcon.SensorType
	// regionedSensorType is the legacy region-specific sensor type, when one exists.
	regionedSensorType falcon.SensorType
}

// repoVariant is a single repository backing a logical container image.
type repoVariant struct {
	sensorType falcon.SensorType
	repository string
	regioned   bool
}

// variants returns the repositories backing the image, regionless repository first.
func (si sensorImage) variants(cloud string) []repoVariant {
	variants := []repoVariant{{
		sensorType: si.sensorType,
		repository: falcon.FalconContainerSensorImageURI(falcon.Cloud(cloud), si.sensorType),
	}}

	if si.regionedSensorType != "" {
		variants = append(variants, repoVariant{
			sensorType: si.regionedSensorType,
			repository: falcon.FalconContainerSensorImageURI(falcon.Cloud(cloud), si.regionedSensorType),
			regioned:   true,
		})
	}

	return variants
}

func main() {
	fdk.Run(context.Background(), newHandler)
}

func newHandler(_ context.Context, logger *slog.Logger, _ fdk.SkipCfg) fdk.Handler {
	debug := false
	var err error
	envDebug := os.Getenv("DEBUG")

	if envDebug != "" {
		debug, err = strconv.ParseBool(envDebug)
		if err != nil {
			log.Fatal(err)
		}
	}

	if debug {
		slog.SetLogLoggerLevel(slog.LevelDebug)
		slog.Debug("DEBUG mode is enabled. DO NOT USE IN PRODUCTION.")
	}

	mux := fdk.NewMux()
	mux.Post("/sync-images", fdk.HandlerFn(func(ctx context.Context, r fdk.Request) fdk.Response {
		accessToken := r.AccessToken

		client, cloud, err := newFalconClient(accessToken)
		if err != nil {
			logger.Error("failed to create falcon client", "error", err)
			return fdk.Response{
				Code: 500,
				Body: fdk.JSON(map[string]interface{}{
					"error": err.Error(),
				}),
			}
		}

		imageData, err := getImages(client, cloud)
		if err != nil {
			logger.Error("failed to get images", "error", err)
			return fdk.Response{
				Code: 500,
				Body: fdk.JSON(map[string]interface{}{
					"error": err.Error(),
				}),
			}
		}

		// TODO: better way to determine we are running in a foundry function?
		if accessToken != "" {
			err = falconapi.WriteToCollection(client, imageData)
			if err != nil {
				return fdk.Response{
					Code: 500,
					Body: fdk.JSON(map[string]interface{}{
						"error": err.Error(),
					}),
				}
			}
		}

		return fdk.Response{
			Code: 200,
			Body: fdk.JSON(imageData),
		}
	}))
	return mux
}

// newFalconClient creates a new Falcon client.
func newFalconClient(token string) (*client.CrowdStrikeAPISpecification, string, error) {
	ctx := context.Background()
	opts := fdk.FalconClientOpts()
	cloud := opts.Cloud
	userAgent := fmt.Sprintf("%s foundry-container-registry/%s", opts.UserAgent, version.Version)

	if os.Getenv("FALCON_CLOUD") != "" {
		cloud = os.Getenv("FALCON_CLOUD")
	}

	apiConfig := &falcon.ApiConfig{
		AccessToken:       token,
		Cloud:             falcon.Cloud(cloud),
		Context:           ctx,
		UserAgentOverride: userAgent,
	}

	if apiConfig.AccessToken == "" {
		apiConfig.ClientId = os.Getenv("FALCON_CLIENT_ID")
		apiConfig.ClientSecret = os.Getenv("FALCON_CLIENT_SECRET")
	}

	// When cloud is set to autodiscover, the client will attempt to determine the cloud based on the API response and update the config.
	// When the NewClient function returns, the cloud will be set to the actual cloud used.
	cloud = apiConfig.Cloud.String()

	slog.Debug("Creating Falcon client", "cloud", apiConfig.Cloud.String(), "user_agent", userAgent) //nolint:gosec // G706 - cloud is an SDK enum and userAgent is built from constants; no injection risk

	client, err := falcon.NewClient(apiConfig)

	return client, cloud, err
}

// getImages returns a list of images and tags from the CrowdStrike API.
func getImages(client *client.CrowdStrikeAPISpecification, cloud string) (ImageList, error) {
	slog.Info("Starting image retrieval process", "cloud", cloud)
	startTime := time.Now()
	ctx := context.Background()

	cid, err := falconapi.GetCID(ctx, client)
	if err != nil {
		return ImageList{}, fmt.Errorf("error getting Falcon CID: %v", err)
	}
	slog.Debug("Retrieved CID successfully", "cid", cid)

	type sensorResult struct {
		image Image
		index int
		err   error
	}

	sensorImages := allSensorImages()
	resultChan := make(chan sensorResult, len(sensorImages))
	var wg sync.WaitGroup

	for i, si := range sensorImages {
		slog.Info("Processing sensor type", "type", si.sensorType)
		wg.Add(1)
		go func(si sensorImage, index int) {
			defer wg.Done()

			imageInfo, err := buildImage(ctx, client, cloud, cid, si)
			resultChan <- sensorResult{
				image: imageInfo,
				index: index,
				err:   err,
			}
		}(si, i)
	}

	// Close result channel once all goroutines complete
	go func() {
		wg.Wait()
		close(resultChan)
	}()

	// Collect and sort results
	results := make([]sensorResult, 0, len(sensorImages))
	for result := range resultChan {
		if result.err != nil {
			return ImageList{}, result.err
		}
		results = append(results, result)
	}

	// Sort results based on original index
	sort.Slice(results, func(i, j int) bool {
		return results[i].index < results[j].index
	})

	// Extract images in correct order
	images := make([]Image, len(results))
	for i, result := range results {
		images[i] = result.image
	}

	regInfo := ImageList{
		Updated:    time.Now(),
		DurationMs: time.Since(startTime).Milliseconds(),
		Images:     images,
	}

	slog.Info("Completed image retrieval", "duration_ms", regInfo.DurationMs, "image_count", len(regInfo.Images))
	return regInfo, nil
}

// buildImage retrieves the metadata and tags for a logical container image.
// Tags are collected from every repository backing the image so that the legacy
// regioned tags and the current regionless tags are returned together.
func buildImage(ctx context.Context, client *client.CrowdStrikeAPISpecification, cloud string, cid string, si sensorImage) (Image, error) {
	imageInfo := Image{}

	variants := si.variants(cloud)
	primaryVariant := variants[0]

	prefix := loginPrefix(si.sensorType)
	user := falconapi.RegistryLogin(prefix, cid)

	slog.Debug("Getting registry token", "sensor_type", si.sensorType, "login_prefix", prefix, "user", user)
	pass, err := falconapi.RegistryToken(ctx, client, si.sensorType)
	if err != nil {
		return Image{}, fmt.Errorf("error getting registry token for %v: %v", si.sensorType, err)
	}

	rc := registry.NewRegistryConfig(user, pass)

	slog.Debug("Constructed sensor URI", "sensor_type", si.sensorType, "uri", primaryVariant.repository)

	imageInfo.Registry = strings.Split(primaryVariant.repository, "/")[0]
	imageInfo.Repository = primaryVariant.repository

	name, description := sensorImageInfo(si.sensorType)
	imageInfo.Name = name
	imageInfo.Description = description

	var allTags []Tag
	for _, v := range variants {
		variantTags, err := collectTags(rc, v)
		if err != nil {
			return Image{}, err
		}
		allTags = append(allTags, variantTags...)

		if v.regioned && len(variantTags) > 0 {
			imageInfo.RegionedRepository = v.repository
		}
	}

	sortTags(allTags)
	imageInfo.Tags = allTags

	if len(allTags) > 0 {
		latest := allTags[len(allTags)-1]
		imageInfo.LatestTag = latest.Name
		imageInfo.LatestDigest = latest.Digest
		slog.Debug("Latest tag", "repository", imageInfo.Repository, "tag", imageInfo.LatestTag, "digest", imageInfo.LatestDigest)
	}

	return imageInfo, nil
}

// collectTags returns the tags of a single repository backing a logical image,
// in ascending order.
func collectTags(rc registry.Config, v repoVariant) ([]Tag, error) {
	slog.Debug("Getting repository tags", "repository", v.repository)
	tags, err := rc.GetRepositoryTags(v.repository)
	if err != nil {
		return nil, fmt.Errorf("error listing repository tags for %v: %v", v.repository, err)
	}
	slog.Debug("Retrieved tags", "repository", v.repository, "tag_count", len(tags), "tags", tags)

	tags = filterTags(v.sensorType, tags)

	processed, err := processTagsConcurrently(tags, v, rc)
	if err != nil {
		return nil, fmt.Errorf("error processing tags for %v: %v", v.sensorType, err)
	}

	return processed, nil
}

// filterTags applies the tag filtering and ordering rules for the given sensor type.
func filterTags(sensorType falcon.SensorType, tags []string) []string {
	switch sensorType {
	case falcon.ImageSensor, falcon.RegionedImageSensor, falcon.FCSCli, falcon.SHRAController, falcon.SHRAExecutor:
		slog.Debug("Sorting semver tags", "sensor_type", sensorType)
		return semverSort(tags)
	case falcon.NodeSensor, falcon.RegionedNodeSensor, falcon.SidecarSensor, falcon.RegionedSidecarSensor:
		slog.Debug("Filtering EOS tags < 7.04", "sensor_type", sensorType)

		// Remove tags that are end-of-life (EOL) for the specified sensor type
		return removeEOLSensorTags(tags)
	default:
		return tags
	}
}

// sortTags orders the regionless and regioned tags of an image by their leading
// x.y.z version so both sets read as a single ascending history. The sort is stable,
// preserving each repository's own ordering for tags that share a version.
func sortTags(tags []Tag) {
	sort.SliceStable(tags, func(i, j int) bool {
		vi, erri := tagVersion(tags[i].Name)
		vj, errj := tagVersion(tags[j].Name)

		switch {
		case erri != nil && errj != nil:
			return false
		case erri != nil:
			// Sort unparseable tags to the front, ahead of any known version.
			return true
		case errj != nil:
			return false
		default:
			return vi.LessThan(vj)
		}
	})
}

// tagVersion parses the leading x.y.z version of a tag, discarding any build
// metadata that follows it (for example 7.26.0-18005-1.falcon-linux.Release.US-2).
func tagVersion(tag string) (*semver.Version, error) {
	return semver.NewVersion(strings.Split(tag, "-")[0])
}

// removeEOLSensorTags removes tags that are end-of-life (EOL) for the specified sensor type.
func removeEOLSensorTags(tags []string) []string {
	filteredTags := []string{}
	for _, tag := range tags {
		if v, err := tagVersion(tag); err == nil {
			constraint, _ := semver.NewConstraint(">= 7.04.0")
			if constraint.Check(v) {
				filteredTags = append(filteredTags, tag)
			}
		}
	}

	return filteredTags
}

// processTagsConcurrently processes container image tags concurrently.
func processTagsConcurrently(tags []string, v repoVariant, rc registry.Config) ([]Tag, error) {
	type result struct {
		tag    string
		digest string
		archs  []string
		err    error
		index  int
	}

	resultChan := make(chan result, len(tags))
	var wg sync.WaitGroup

	// Create a semaphore to limit concurrent operations
	maxConcurrent := 10
	semaphore := make(chan struct{}, maxConcurrent)

	// Launch goroutines for each tag
	for i, tag := range tags {
		wg.Add(1)
		go func(tag string, index int) {
			// Acquire semaphore
			semaphore <- struct{}{}
			defer func() {
				// Release semaphore
				<-semaphore
				wg.Done()
			}()

			slog.Debug("Processing image tag", "repository", v.repository, "tag", tag)

			digest, err := rc.GetImageDigest(v.repository, tag)
			if err != nil {
				resultChan <- result{
					tag:   tag,
					err:   fmt.Errorf("error getting digest for tag: %v", err),
					index: index,
				}
				return
			}

			archs := archInTag(v.repository, tag, rc)
			slog.Debug("Image tag details", "tag", tag, "digest", digest, "architectures", archs)

			resultChan <- result{
				tag:    tag,
				digest: digest,
				archs:  archs,
				index:  index,
			}
		}(tag, i)
	}

	// Close result channel once all goroutines complete
	go func() {
		wg.Wait()
		close(resultChan)
	}()

	// Collect results
	results := make([]result, 0, len(tags))
	for r := range resultChan {
		if r.err != nil {
			return nil, fmt.Errorf("error getting digest: %w", r.err)
		}
		results = append(results, r)
	}

	// Sort results based on original index
	sort.Slice(results, func(i, j int) bool {
		return results[i].index < results[j].index
	})

	// Build the tag list, recording the repository each tag came from so regioned
	// and regionless tags stay distinguishable once they are merged.
	processed := make([]Tag, 0, len(results))
	for _, r := range results {
		processed = append(processed, Tag{
			Name:       r.tag,
			Digest:     r.digest,
			Arch:       r.archs,
			Repository: v.repository,
			Regioned:   v.regioned,
		})
	}

	return processed, nil
}

// sensorImageInfo returns the name and description for the specified sensor type.
func sensorImageInfo(sensorType falcon.SensorType) (string, string) {
	name := ""
	description := ""

	switch sensorType {
	case falcon.ImageSensor:
		name = "Falcon Image Assessment at Runtime (IAR)"
		description = "The Falcon Image Assessment at Runtime (IAR) container image performs real-time vulnerability assessment of container images as they are launched in your Kubernetes environment. It ensures comprehensive container security by scanning all running images, including those from registries not directly connected to CrowdStrike."
	case falcon.SidecarSensor:
		name = "Falcon Container Sensor for Linux"
		description = "The Falcon Container Sensor for Linux container image provides runtime security for containerized workloads in Kubernetes environments by operating as a sidecar container. It's specifically designed to protect pods in environments where kernel-level access isn't available, such as AWS Fargate or Microsoft ACI."
	case falcon.KacSensor:
		name = "Falcon Kubernetes Admission Controller"
		description = "The Falcon Kubernetes Admission Controller container image enforces security policies and validates container images before they are deployed to your Kubernetes cluster. It integrates with CrowdStrike's container security to provide runtime protection and vulnerability management."
	case falcon.NodeSensor:
		name = "Falcon Sensor for Linux (DaemonSet)"
		description = "The Falcon Sensor for Linux container image, deployed as a DaemonSet, provides advanced threat protection and workload visibility across all your Kubernetes nodes. It delivers kernel-level security for both the Linux host operating system and its running containers, with real-time threat detection and prevention capabilities."
	case falcon.FCSCli:
		name = "Falcon Cloud Security (FCS) CLI"
		description = "The Falcon Cloud Security (FCS) CLI container image enables security assessment of Infrastructure as Code (IaC) before deployment, detecting misconfigurations and embedded secrets."
	case falcon.SHRAController:
		name = "Self-hosted Registry Assessment Jobs Controller"
		description = "Self-hosted Registry Assessment (SHRA) Jobs Controller orchestrates and manages image scanning tasks for self-hosted container registries. It coordinates with the Scanner Executor containers to ensure systematic assessment of images, providing vulnerability scanning for private and air-gapped environments."
	case falcon.SHRAExecutor:
		name = "Self-hosted Registry Assessment Executor"
		description = "Self-hosted Registry Assessment (SHRA) Executor performs the actual vulnerability scanning of container images in self-hosted registries. Deployed by the Jobs Controller, it analyzes images for security risks and compliance issues, then reports findings back to the CrowdStrike Cloud."
	}
	return name, description
}

// archInTag returns the architecture from the tag.
func archInTag(repository string, tag string, rc registry.Config) []string {
	archs, err := rc.GetImageArchitecture(repository, tag)
	if err != nil {
		slog.Warn("Failed to get architectures from manifest", "repository", repository, "tag", tag, "error", err, "falling_back_to", []string{"unknown"})
		return []string{"unknown"}
	}

	slog.Debug("Got architectures from manifest", "repository", repository, "tag", tag, "architectures", archs)
	return archs
}

// semverSort sorts the tags in semver order.
func semverSort(tags []string) []string {
	sv := make([]*semver.Version, 0, len(tags))

	for _, r := range tags {
		v, err := semver.NewVersion(r)
		if err != nil {
			// Don't fail on invalid semver tags, just log and continue
			slog.Warn("Skipping invalid semver tag", "tag", r, "error", err)
			continue
		}
		sv = append(sv, v)
	}

	if len(sv) == 0 {
		slog.Warn("No valid semver tags found", "tags", tags)
		return tags
	}

	sort.Sort(semver.Collection(sv))

	// Rebuild the sorted tag list
	result := make([]string, len(sv))
	for i, v := range sv {
		result[i] = v.Original()
	}

	slog.Debug("Semver results", "tags", result)

	return result
}

// allSensorImages returns every logical container image, pairing the current
// regionless sensor type with its legacy regioned counterpart where one exists.
func allSensorImages() []sensorImage {
	return []sensorImage{
		{sensorType: falcon.NodeSensor, regionedSensorType: falcon.RegionedNodeSensor},
		{sensorType: falcon.SidecarSensor, regionedSensorType: falcon.RegionedSidecarSensor},
		{sensorType: falcon.ImageSensor, regionedSensorType: falcon.RegionedImageSensor},
		{sensorType: falcon.KacSensor, regionedSensorType: falcon.RegionedKacSensor},
		{sensorType: falcon.FCSCli},
		{sensorType: falcon.SHRAController},
		{sensorType: falcon.SHRAExecutor},
	}
}

// loginPrefix returns the prefix for the registry login based on the sensor type.
func loginPrefix(sensor falcon.SensorType) string {
	switch sensor {
	case falcon.FCSCli:
		return "fh"
	default:
		return "fc"
	}
}
