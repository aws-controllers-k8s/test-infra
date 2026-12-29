// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//     http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package command

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ecrpublic"
	"github.com/aws/aws-sdk-go-v2/service/ecrpublic/types"
)

const (
	ECR_TAGS_MAX_CAPACITY       = 500
	patchJobsSourceFiles        = "./prow/jobs/jobs.yaml:prow/jobs/jobs.yaml"
	patchJobCommitBranchPrefix  = "ack-bot/built-and-pushed-images-%d"
	patchJobPRSubject           = "Patch Prow Jobs Image Version"
	patchJobPRDescriptionPrefix = "Regenerated jobs.yaml with new prow job versions for %v\n"
)

func validateBooleanFlag(flag string, flagName string) (bool, error) {
	if flag == "true" || flag == "false" {
		return flag == "true", nil
	}
	return false, fmt.Errorf("invalid value for boolean flag %s: %v. Only accepts true or false", flagName, flag)
}

func listEcrProwImageDetails(repositoryName string) ([]types.ImageDetail, error) {
	ctx := context.Background()

	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	if err != nil {
		return nil, fmt.Errorf("unable to load config, %v", err)
	}

	svc := ecrpublic.NewFromConfig(cfg)
	describeImagesInput := &ecrpublic.DescribeImagesInput{
		RepositoryName: aws.String(repositoryName),
		MaxResults:     aws.Int32(ECR_TAGS_MAX_CAPACITY),
	}

	describeImagesOutput := &ecrpublic.DescribeImagesOutput{
		NextToken: aws.String(""),
	}

	imageDetails := make([]types.ImageDetail, 0, ECR_TAGS_MAX_CAPACITY)
	for describeImagesOutput.NextToken != nil {
		describeImagesOutput, err = svc.DescribeImages(ctx, describeImagesInput)
		if err != nil {
			return nil, fmt.Errorf("failure encountered while describing images for %v: %s", *describeImagesInput, err)
		}
		imageDetails = append(imageDetails, describeImagesOutput.ImageDetails...)
		describeImagesInput.NextToken = describeImagesOutput.NextToken
	}

	return imageDetails, nil
}

func getEcrImageVersionList(imageDetails []types.ImageDetail) []string {

	pattern := `-[0-9]`
	regex := regexp.MustCompile(pattern)
	versions := make([]string, 0, ECR_TAGS_MAX_CAPACITY)

	for _, imageDetail := range imageDetails {
		for _, tag := range imageDetail.ImageTags {
			if regex.MatchString(tag) {
				versions = append(versions, tag)
				break
			}
		}
	}
	return versions
}

func getHighestEcrImageVersionMap(versions []string) map[string]string {

	imageTagsMap := make(map[string]string)

	for _, version := range versions {
		// skip tags with no prefix
		temp := strings.Split(version, "-")
		if len(temp) < 2 {
			continue
		}

		tagInList := temp[len(temp)-1]
		imageTagKey := strings.Join(temp[:len(temp)-1], "-")
		currentTag, ok := imageTagsMap[imageTagKey]

		// put tagInList in imageTagsMap it's not there, or if tagInList is greater than currentTag in map
		if replace, err := isGreaterVersion(tagInList, currentTag); !ok || err == nil && replace {
			imageTagsMap[imageTagKey] = tagInList
		}
	}

	return imageTagsMap
}

func compareImageVersions(configTagsMap, ecrTagsMap map[string]string) (map[string]string, error) {

	tagsToBuild := make(map[string]string)

	for configTagKey, configTag := range configTagsMap {
		// sample configTag: prow-controller-release-temp-0.0.3
		temp := strings.Split(configTag, "-")

		// joins the tag so it can be retrieved for ecrTagMap
		// key would be prow-controller-release-tag
		key := strings.Join(temp[:len(temp)-1], "-")
		// tag would be 0.0.3
		latestTag := temp[len(temp)-1]
		ecrTag, ok := ecrTagsMap[key]
		// if tag is not in ECR, add to tags to build
		if !ok {
			tagsToBuild[configTagKey] = configTag
			continue
		}

		needToUpdate, err := isGreaterVersion(latestTag, ecrTag)
		if err != nil {
			return nil, fmt.Errorf("unable to compare %s and %s: %v", latestTag, ecrTag, err)
		}

		if needToUpdate {
			tagsToBuild[configTagKey] = strings.Join(temp, "-")
		}
	}

	return tagsToBuild, nil
}

func buildAndPushImages(
	imageConfigPath,
	imagesDir,
	ecrRepoName,
	buildConfigPath string,
	shouldPushImages bool,
) (tagsToBuild map[string]string, err error) {
	imagesConfig, err := readCurrentImagesConfig(imageConfigPath)
	if err != nil {
		return nil, err
	}

	log.Printf("Successfully read versions in %s\n", imageConfigPath)

	log.Printf("Attempting to list images from %s\n", ecrRepoName)
	imageDetails, err := listEcrProwImageDetails(ecrRepoName)
	if err != nil {
		return nil, err
	}
	log.Printf("Successfully listed Prow Image details from %s\n", ecrRepoName)

	versions := getEcrImageVersionList(imageDetails)
	log.Println("Successfully retrieved version list from image details")

	ecrImageTags := getHighestEcrImageVersionMap(versions)
	log.Println("Successfully cleaned versions")

	tagsToBuild, err = compareImageVersions(imagesConfig.Images, ecrImageTags)
	if err != nil {
		return
	}
	log.Println("Successfully compared versions")

	if len(tagsToBuild) == 0 {
		log.Println("All prow image versions are up to date. Skipping image building...")
		return
	}

	buildConfigData, err := readBuildConfigFile(buildConfigPath)
	if err != nil {
		return
	}

	log.Printf("Tags to build:\n %v\n", tagsToBuild)
	log.Printf("Building images with GO_VERSION %s and EKS_DISTRO_VERSION %s\n", buildConfigData.GoVersion, buildConfigData.EksDistroVersion)
	if err = buildImages(tagsToBuild, buildConfigData, imagesDir); err != nil {
		return
	}
	log.Println("Successfully built all images")

	if shouldPushImages {
		if err = tagAndPushImages(imagesConfig.ImageRepo, tagsToBuild); err != nil {
			return
		}
		log.Println("Successfully tagged and pushed images")
	}

	return
}

func buildContextForImage(postfix string) string {
	switch postfix {
	// These Dockerfiles build ./prow/jobs/tools/cmd and need the root go.mod.
	case "build-prow-images", "upgrade-go-version", "scan-controllers-cve", "detect-api-changes", "leak-sweeper":
		return "."
	case "agent-plugin":
		return "./prow/plugins/agent-plugin"
	case "add-resource":
		return "./prow/agent-workflows/agents"
	default:
		return "./prow/jobs/images"
	}
}

// forEachParallel runs fn on each key, at most GOMAXPROCS at a time.
func forEachParallel(keys []string, fn func(key string) error) error {
	sem := make(chan struct{}, runtime.GOMAXPROCS(0))
	errs := make([]error, len(keys))
	var wg sync.WaitGroup
	for i, key := range keys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			errs[i] = fn(key)
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func buildImages(tagsToBuild map[string]string, buildArgs *BuildConfig, imagesDir string) error {
	goVersion := buildArgs.GoVersion
	eksDistroVersion := fmt.Sprintf("public.ecr.aws/eks-distro-build-tooling/eks-distro-minimal-base-nonroot:%s", buildArgs.EksDistroVersion)

	return forEachParallel(sortedKeys(tagsToBuild), func(postfix string) error {
		args := []string{
			"build",
			"-f",
			fmt.Sprintf("%s/Dockerfile.%s", imagesDir, postfix),
			"-t",
			fmt.Sprintf("prow/%s", postfix),
			"--arch",
			"amd64",
			"--build-arg",
			fmt.Sprintf("GO_VERSION=%s", goVersion),
			"--build-arg",
			fmt.Sprintf("BASE_IMAGE=%s", eksDistroVersion),
			buildContextForImage(postfix),
		}
		stdout, err := exec.Command("buildah", args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("unable to build images for %s. stdout: %s\n: %v", postfix, stdout, err)
		}
		log.Printf("Built image %s\n", postfix)
		return nil
	})
}

func tagAndPushImages(imageRepository string, tagsToBuild map[string]string) error {
	return forEachParallel(sortedKeys(tagsToBuild), func(postfix string) error {
		destination := fmt.Sprintf("%s:%s", imageRepository, tagsToBuild[postfix])
		stdout, err := exec.Command("buildah", "tag", fmt.Sprintf("prow/%s", postfix), destination).CombinedOutput()
		if err != nil {
			return fmt.Errorf("unable to tag images for %s\n%s\n%v", postfix, stdout, err)
		}
		stdout, err = exec.Command("buildah", "push", destination).CombinedOutput()
		if err != nil {
			return fmt.Errorf("unable to push %s to %s \n%s\n%v", postfix, destination, stdout, err)
		}
		log.Printf("Pushed image %s\n", destination)
		return nil
	})
}

// writeBuiltTags outputs built tags to stdout
func writeBuiltTags(tagsToBuild map[string]string) {
	if len(tagsToBuild) == 0 {
		log.Println("No tags to built")
		return
	}

	for key, value := range tagsToBuild {
		fmt.Printf("%s: %s\n", key, value)
	}
}
