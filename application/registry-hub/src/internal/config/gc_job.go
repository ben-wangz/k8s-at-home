package config

import (
	"errors"
	"os"
	"strings"
)

type GCJobResources struct {
	Requests map[string]string `json:"requests,omitempty"`
	Limits   map[string]string `json:"limits,omitempty"`
}

func loadGCConfig(cfg *Config) error {
	cfg.GCMode = strings.ToLower(value("REGISTRY_HUB_GC_MODE", "disabled"))
	cfg.GCExecutable = os.Getenv("REGISTRY_HUB_GC_EXECUTABLE")
	cfg.GCConfig = os.Getenv("REGISTRY_HUB_GC_CONFIG")
	cfg.GCLifecycleExecutable = os.Getenv("REGISTRY_HUB_DISTRIBUTION_LIFECYCLE_EXECUTABLE")
	cfg.GCLifecycleConfig = os.Getenv("REGISTRY_HUB_DISTRIBUTION_LIFECYCLE_CONFIG")
	cfg.GCImage = os.Getenv("REGISTRY_HUB_GC_JOB_IMAGE")
	cfg.GCConfigMap = os.Getenv("REGISTRY_HUB_GC_JOB_CONFIGMAP")
	cfg.GCConfigDigest = os.Getenv("REGISTRY_HUB_GC_JOB_CONFIG_DIGEST")
	cfg.GCEnvSecret = os.Getenv("REGISTRY_HUB_GC_JOB_ENV_SECRET")
	cfg.GCConfigKey = value("REGISTRY_HUB_GC_JOB_CONFIG_KEY", "config.yml")
	cfg.GCStoragePVC = os.Getenv("REGISTRY_HUB_GC_JOB_STORAGE_PVC")
	cfg.GCServiceAccount = os.Getenv("REGISTRY_HUB_GC_JOB_SERVICE_ACCOUNT")
	cfg.GCNamespace = os.Getenv("POD_NAMESPACE")
	cfg.GCUniqueWriterConfirmed = strings.EqualFold(os.Getenv("REGISTRY_HUB_GC_UNIQUE_WRITER_CONFIRMED"), "true")
	cfg.GCUploadPurgingDisabled = strings.EqualFold(os.Getenv("REGISTRY_HUB_GC_UPLOAD_PURGING_DISABLED"), "true")

	pullSecrets, secretsErr := loadJSON[[]ImagePullSecretReference]("REGISTRY_HUB_GC_JOB_IMAGE_PULL_SECRETS")
	resources, resourcesErr := loadJSON[GCJobResources]("REGISTRY_HUB_GC_JOB_RESOURCES")
	cfg.GCImagePullSecrets, cfg.GCResources = pullSecrets, resources
	return errors.Join(secretsErr, resourcesErr)
}
