package app

import (
	"strings"

	"shutter/internal/control"
)

// Feature names one optional part of Control.
type Feature string

const (
	FeatureSpaceRegistry    Feature = "spaceRegistry"
	FeatureJobAPI           Feature = "jobApi"
	FeatureEdgeConfig       Feature = "edgeConfig"
	FeatureAdminAPI         Feature = "adminApi"
	FeatureMasterStore      Feature = "masterStore"
	FeatureSourcePurge      Feature = "sourcePurge"
	FeatureImgproxy         Feature = "imgproxy"
	FeatureExecutorDispatch Feature = "executorDispatch"
)

// featureOrder is the order the boot report lists features in.
var featureOrder = []Feature{
	FeatureSpaceRegistry,
	FeatureJobAPI,
	FeatureEdgeConfig,
	FeatureAdminAPI,
	FeatureMasterStore,
	FeatureSourcePurge,
	FeatureImgproxy,
	FeatureExecutorDispatch,
}

var (
	s3Inputs       = []string{"S3_ENDPOINT", "S3_ACCESS_KEY_ID", "S3_SECRET_ACCESS_KEY"}
	registryInputs = []string{"DATABASE_URL", "SHUTTER_ENCRYPTION_KEY"}
)

func inputs(groups ...[]string) []string {
	names := []string{}
	for _, group := range groups {
		names = append(names, group...)
	}

	return names
}

// featureInputs lists every optional feature and the environment variables that
// enable it. This table is the one place a "feature X is unavailable because Y"
// decision is made; Build reads the same names, so the boot report and the
// wiring cannot disagree.
var featureInputs = map[Feature][]string{
	FeatureSpaceRegistry: registryInputs,
	FeatureJobAPI:        registryInputs,
	FeatureEdgeConfig:    inputs(registryInputs, []string{"EDGE_CONFIG_TOKEN"}),
	FeatureAdminAPI:      inputs(registryInputs, []string{"ADMIN_API_TOKEN"}),
	FeatureMasterStore:   inputs(s3Inputs, []string{"S3_BUCKET"}),
	FeatureSourcePurge: inputs(registryInputs, s3Inputs, []string{
		"S3_BUCKET", "CLOUDFLARE_ZONE_ID", "CLOUDFLARE_CACHE_PURGE_TOKEN", "EDGE_BASE_URL", "ORIGIN_AUTH_TOKEN",
	}),
	FeatureImgproxy: {"IMGPROXY_BASE_URL", "IMGPROXY_KEY", "IMGPROXY_SALT", "IMGPROXY_SECRET"},
	FeatureExecutorDispatch: {
		"VIDEO_EXECUTOR_BASE_URL", "VIDEO_EXECUTOR_TOKEN", "PDF_EXECUTOR_BASE_URL", "PDF_EXECUTOR_TOKEN",
	},
}

// variable returns the value of one of the variables a feature can need, "" when
// it is unset.
func variable(env control.Env, name string) string {
	switch name {
	case "DATABASE_URL":
		return env.DatabaseURL
	case "SHUTTER_ENCRYPTION_KEY":
		return env.ShutterEncryptionKey
	case "EDGE_CONFIG_TOKEN":
		return env.EdgeConfigToken
	case "ADMIN_API_TOKEN":
		return env.AdminAPIToken
	case "S3_ENDPOINT":
		return env.S3Endpoint
	case "S3_BUCKET":
		return env.S3Bucket
	case "S3_ACCESS_KEY_ID":
		return env.S3AccessKeyID
	case "S3_SECRET_ACCESS_KEY":
		return env.S3SecretAccessKey
	case "CLOUDFLARE_ZONE_ID":
		return env.CloudflareZoneID
	case "CLOUDFLARE_CACHE_PURGE_TOKEN":
		return env.CloudflareCachePurgeToken
	case "EDGE_BASE_URL":
		return env.EdgeBaseURL
	case "ORIGIN_AUTH_TOKEN":
		return env.OriginAuthToken
	case "IMGPROXY_BASE_URL":
		return env.ImgproxyBaseURL
	case "IMGPROXY_KEY":
		return env.ImgproxyKey
	case "IMGPROXY_SALT":
		return env.ImgproxySalt
	case "IMGPROXY_SECRET":
		return env.ImgproxySecret
	case "VIDEO_EXECUTOR_BASE_URL":
		return env.VideoExecutorBaseURL
	case "VIDEO_EXECUTOR_TOKEN":
		return env.VideoExecutorToken
	case "PDF_EXECUTOR_BASE_URL":
		return env.PDFExecutorBaseURL
	case "PDF_EXECUTOR_TOKEN":
		return env.PDFExecutorToken
	default:
		return ""
	}
}

// missing lists the variables of names the environment does not set, in order.
func missing(env control.Env, names []string) []string {
	absent := []string{}
	for _, name := range names {
		if variable(env, name) == "" {
			absent = append(absent, name)
		}
	}

	return absent
}

// Features says, for every optional feature, which environment variables are
// missing for it. A feature with none missing is ready.
type Features map[Feature][]string

// Ready reports whether the feature has every variable it needs.
func (features Features) Ready(feature Feature) bool {
	return len(features[feature]) == 0
}

func readFeatures(env control.Env) Features {
	features := Features{}
	for _, feature := range featureOrder {
		features[feature] = missing(env, featureInputs[feature])
	}

	return features
}

// FeatureReport is the boot report as the fields of one
// `control.service.features` event: how many features are not ready and, when
// any, `feature=VAR,VAR feature=VAR`. It names variables, never values.
func FeatureReport(features Features) (count int64, report string) {
	entries := []string{}
	for _, feature := range featureOrder {
		if absent := features[feature]; len(absent) > 0 {
			entries = append(entries, string(feature)+"="+strings.Join(absent, ","))
		}
	}

	return int64(len(entries)), strings.Join(entries, " ")
}
