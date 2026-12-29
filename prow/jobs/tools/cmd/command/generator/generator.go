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

package generator

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"text/template"
	"time"

	"gopkg.in/yaml.v3"
)

// Structure for prow job versions stored in
// images_config.yaml
type ImageContext struct {
	ImageRepo string            `yaml:"image_repo"`
	Images    map[string]string `yaml:"images"`
}

// Structure for prow job configurations stored in
// jobs.yaml
type JobsConfig struct {
	PeriodicsEnabled              bool              `yaml:"periodics_enabled"`
	AWSServices                   []string          `yaml:"aws_services"`
	CarmTestServices              []string          `yaml:"carm_test_services"`
	IRSTestServices               []string          `yaml:"irs_test_services"`
	IgnoreFieldDriftTestServices  []string          `yaml:"ignore_field_drift_test_services"`
	ChainsawTestServices          []string          `yaml:"chainsaw_test_services"`
	SoakTestOnReleaseServiceNames []string          `yaml:"soak_test_on_release_service_names"`
	CodegenPresubmitServices      []string          `yaml:"code_gen_presubmit_services"`
	RuntimePresubmitServices      []string          `yaml:"runtime_presubmit_services"`
	ACKTestPresubmitServices      []string          `yaml:"acktest_presubmit_services"`
	APINotificationServices       []string          `yaml:"api_notification_services"`
	APINotificationMaxOpenIssues  int               `yaml:"api_notification_max_open_issues"`
	LeakSweeper                   LeakSweeperConfig `yaml:"leak_sweeper"`
	// PresubmitCluster routes pre-submit jobs to a named Prow build cluster
	// (the kubeconfig context name, e.g. "build"). Empty => jobs omit the
	// `cluster:` field and run on the implicit in-cluster "default" cluster.
	PresubmitCluster string `yaml:"presubmit_cluster"`
}

// LeakSweeperConfig holds the settings of the weekly leak-sweeper periodic. The
// leak-sweeper command validates them when the job runs.
type LeakSweeperConfig struct {
	// Mode is "dry-run" (scan only) or "apply" (delete).
	Mode string `yaml:"mode"`
	// ApplyServices lists the services whose accounts may be deleted from in apply mode.
	ApplyServices []string `yaml:"apply_services"`
	// MaxRemovePerAccount refuses an account whose scan would remove more resources.
	MaxRemovePerAccount int `yaml:"max_remove_per_account"`
}

func loadImages(imageConfigPath string) (*ImageContext, error) {

	fileData, err := os.ReadFile(imageConfigPath)
	if err != nil {
		return nil, fmt.Errorf("unable to read file %s: %v", imageConfigPath, err)
	}

	var imageContext *ImageContext
	if err = yaml.Unmarshal(fileData, &imageContext); err != nil {
		return nil, fmt.Errorf("unable to unmarshall imageConfig: %v", err)
	}
	return imageContext, nil
}

func loadConfig(configPath string) (*JobsConfig, error) {
	fileData, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("unable to read file %s: %v", configPath, err)
	}

	var config *JobsConfig
	if err = yaml.Unmarshal(fileData, &config); err != nil {
		return nil, fmt.Errorf("unable to unmarshall imageConfig: %v", err)
	}
	if err := validateJobsConfig(config); err != nil {
		return nil, err
	}
	return config, nil
}

// validateJobsConfig rejects configurations that would generate broken jobs.
//
// TODO: also validate the *PresubmitServices lists, which emit extra_refs to
// `<service>-controller` repos and so break on a typo.
func validateJobsConfig(config *JobsConfig) error {
	// yaml.Unmarshal leaves config nil for an empty or comment-only document.
	if config == nil {
		return fmt.Errorf("jobs_config.yaml parsed to nothing; it is empty or contains only comments")
	}

	if len(config.APINotificationServices) == 0 {
		return nil
	}

	if err := ValidateAPINotificationServices(config.APINotificationServices, config.AWSServices); err != nil {
		return err
	}

	// Zero is not "unlimited", so the cap cannot be lost by omission.
	if config.APINotificationMaxOpenIssues <= 0 {
		return fmt.Errorf(
			"api_notification_max_open_issues must be greater than zero when " +
				"api_notification_services is non-empty",
		)
	}

	// A run files at most one issue per service, so a cap above the list length
	// can never bind and is a typo. A cap equal to it is allowed: the open count
	// also includes duplicate and stale issues, so it can still be reached.
	if config.APINotificationMaxOpenIssues > len(config.APINotificationServices) {
		return fmt.Errorf(
			"api_notification_max_open_issues is %d, which cannot bind: only %d service(s) "+
				"are listed in api_notification_services, so the run can never file that many issues",
			config.APINotificationMaxOpenIssues, len(config.APINotificationServices))
	}
	return nil
}

// ValidateAPINotificationServices checks the service list the API change detector
// acts on. It is exported because the running job reads jobs_config.yaml directly,
// bypassing `make prow-gen`. It omits the cap check: the job takes its cap from a
// flag and enforces it in reconcileIssue.
func ValidateAPINotificationServices(services, awsServices []string) error {
	// Only aws_services entries have a service/<svc> label and a pinned
	// controller to diff. This also rejects empty, miscased and untrimmed entries.
	for _, service := range services {
		if !contains(awsServices, service) {
			return fmt.Errorf(
				"api_notification_services lists %q, which is not in aws_services, so the job "+
					"has no pinned controller to diff and no service/%s label to apply; "+
					"onboard it in aws_services first",
				service, service,
			)
		}
	}

	seen := make(map[string]bool, len(services))
	for _, service := range services {
		if seen[service] {
			return fmt.Errorf(
				"api_notification_services lists %q more than once; the run resolves each "+
					"service's existing issue once, so a repeat would file a second issue for it",
				service)
		}
		seen[service] = true
	}
	return nil
}

func contains(arr []string, s string) bool {
	return slices.Contains(arr, s)
}

func loadTemplates(prowJobType, templateDir string, imageContext *ImageContext, config *JobsConfig) (string, error) {

	templateFiles, err := os.ReadDir(templateDir)
	if err != nil {
		return "", fmt.Errorf("unable to read directory %s: %v", templateDir, err)
	}

	var content strings.Builder

	content.WriteString(fmt.Sprintf("%s:\n", prowJobType))
	data := map[string]interface{}{
		"Config":       config,
		"ImageContext": imageContext,
	}

	for _, file := range templateFiles {
		// templateContent, err := template.ParseFS(filename, imageContext.Images[0])
		fileData, _ := os.ReadFile(fmt.Sprintf("%s/%s", templateDir, file.Name()))
		tmpl, err := template.New(file.Name()).Funcs(template.FuncMap{"contains": contains}).Parse(string(fileData))

		if err != nil {
			panic(err)
		}
		err = tmpl.Execute(&content, data)
		if err != nil {
			panic(err)
		}
		content.WriteString("\n")
	}
	return content.String(), err
}

func generateJobs(templatePath, outputPath string, imageContext *ImageContext, config *JobsConfig) error {
	periodicJobsPath := fmt.Sprintf("%s/periodics", templatePath)
	postsubmitJobsPath := fmt.Sprintf("%s/postsubmits", templatePath)
	presubmitJobsPath := fmt.Sprintf("%s/presubmits", templatePath)

	var prowjobsContent strings.Builder
	prowjobsContent.WriteString("# Autogenerated. Do NOT update Manually.\n")
	prowjobsContent.WriteString(fmt.Sprintf("# Last generated on %v\n", time.Now().Format(time.DateTime)))

	var periodicsContent string
	var err error
	if config.PeriodicsEnabled {
		periodicsContent, err = loadTemplates("periodics", periodicJobsPath, imageContext, config)
		if err != nil {
			return err
		}
	} else {
		periodicsContent = "periodics: []\n"
	}
	postSubmitContent, err := loadTemplates("postsubmits", postsubmitJobsPath, imageContext, config)
	if err != nil {
		return err
	}
	presubmitContent, err := loadTemplates("presubmits", presubmitJobsPath, imageContext, config)
	if err != nil {
		return err
	}

	prowjobsContent.WriteString(fmt.Sprintf("%s%s%s", periodicsContent, postSubmitContent, presubmitContent))

	file, err := os.Create(outputPath)
	if err != nil {
		return err
	}
	_, err = file.WriteString(prowjobsContent.String())
	return err
}

func generateLabelSyncConfig(templatePath, outputPath string, config *JobsConfig) error {

	var configContent strings.Builder
	configContent.WriteString("# Autogenerated. Do NOT update Manually\n")
	configContent.WriteString(fmt.Sprintf("# Last generated on %v.\n#\n", time.Now().Format(time.DateTime)))

	tmpl, err := template.ParseFiles(fmt.Sprintf("%s/config/label_sync.tpl", templatePath))
	if err != nil {
		return err
	}
	err = tmpl.Execute(&configContent, config)
	if err != nil {
		return err
	}
	file, err := os.Create(outputPath)
	if err != nil {
		return err
	}

	_, err = file.WriteString(configContent.String())
	return err
}

func addAutoGenHeader(content *strings.Builder) {
	content.WriteString("# Autogenerated. Do NOT update Manually\n")
	fmt.Fprintf(content, "# Last generated on %v.\n#\n", time.Now().Format(time.DateTime))
}

// Generate will generate labels or jobs, depending on variable "what" is.
// what: can be either labels or jobs.
func Generate(what, jobsConfigPath, imagesConfigPath, templatePath, outputPath string) error {
	config, err := loadConfig(jobsConfigPath)
	if err != nil {
		return err
	}

	imageContext, err := loadImages(imagesConfigPath)
	if err != nil {
		return err
	}

	switch what {
	case "jobs":
		err = generateJobs(templatePath, outputPath, imageContext, config)
	case "labels":
		err = generateLabelSyncConfig(templatePath, outputPath, config)
	}
	return err
}

// GenerateManifest processes a single template file with image context and
// writes the result to outputPath. Used for standalone manifests like
// job-config-job.yaml that aren't part of the prow jobs/presubmits/postsubmits
// structure but still need image tag substitution.
func GenerateManifest(imagesConfigPath, templatePath, outputPath string) error {
	imageContext, err := loadImages(imagesConfigPath)
	if err != nil {
		return err
	}

	fileData, err := os.ReadFile(templatePath)
	if err != nil {
		return fmt.Errorf("unable to read template %s: %v", templatePath, err)
	}

	tmpl, err := template.New("manifest").Funcs(template.FuncMap{"contains": contains}).Parse(string(fileData))
	if err != nil {
		return fmt.Errorf("unable to parse template %s: %v", templatePath, err)
	}

	data := map[string]interface{}{
		"ImageContext": imageContext,
	}

	var content strings.Builder
	addAutoGenHeader(&content)

	if err := tmpl.Execute(&content, data); err != nil {
		return fmt.Errorf("unable to execute template %s: %v", templatePath, err)
	}

	file, err := os.Create(outputPath)
	if err != nil {
		return err
	}
	defer file.Close()

	_, err = file.WriteString(content.String())
	return err
}

func GenerateAgentWorkflows(imagesConfigPath, templatePath, outputPath string) error {
	imageContext, err := loadImages(imagesConfigPath)
	if err != nil {
		return err
	}

	data := map[string]interface{}{
		"ImageContext": imageContext,
	}

	templateFiles, err := os.ReadDir(templatePath)
	if err != nil {
		return fmt.Errorf("unable to read directory %s: %v", templatePath, err)
	}

	var content strings.Builder
	addAutoGenHeader(&content)
	content.WriteString("workflows:\n")

	for _, file := range templateFiles {
		// Only process Go template files (.tpl). The templates directory also
		// holds Helm chart templates (e.g. agent-workflow-config.yaml) that use
		// Helm/Sprig functions like "required" and must not be parsed here.
		if !strings.HasSuffix(file.Name(), ".tpl") {
			continue
		}

		fileData, _ := os.ReadFile(fmt.Sprintf("%s/%s", templatePath, file.Name()))
		tmpl, err := template.New(file.Name()).Funcs(template.FuncMap{"contains": contains}).Parse(string(fileData))

		if err != nil {
			panic(err)
		}
		err = tmpl.Execute(&content, data)
		if err != nil {
			panic(err)
		}
		content.WriteString("\n")
	}

	file, err := os.Create(outputPath)
	if file != nil {
		defer file.Close()
	}
	if err != nil {
		return err
	}

	_, err = file.WriteString(content.String())
	return err
}

func GeneratePlugins(
	imagesConfigPath,
	templatePath,
	outputPath string,
) ([]string, error) {
	imageContext, err := loadImages(imagesConfigPath)
	if err != nil {
		return nil, err
	}

	data := map[string]interface{}{
		"ImageContext": imageContext,
	}

	generatedFiles := make([]string, 0)
	for pluginName := range imageContext.Images {

		templateDir := fmt.Sprintf("%s/%s", templatePath, pluginName)
		outputDir := fmt.Sprintf("%s/%s", outputPath, pluginName)

		templateFiles, err := os.ReadDir(templateDir)
		if err != nil {
			return nil, fmt.Errorf("unable to read directory %s: %v", templateDir, err)
		}
		for _, file := range templateFiles {
			var content strings.Builder
			addAutoGenHeader(&content)

			fileData, _ := os.ReadFile(fmt.Sprintf("%s/%s", templateDir, file.Name()))
			tmpl, err := template.New(file.Name()).Funcs(template.FuncMap{"contains": contains}).Parse(string(fileData))

			if err != nil {
				panic(err)
			}
			err = tmpl.Execute(&content, data)
			if err != nil {
				panic(err)
			}

			outputFileName := strings.TrimSuffix(file.Name(), ".tpl") + ".yaml"
			templateOutputPath := fmt.Sprintf("%s/%s", outputDir, outputFileName)
			file, err := os.Create(templateOutputPath)
			if file != nil {
				defer file.Close()
			}
			if err != nil {
				return nil, err
			}

			_, err = file.WriteString(content.String())
			if err != nil {
				return nil, err
			}

			generatedFiles = append(generatedFiles, templateOutputPath)
		}
	}

	return generatedFiles, nil
}
