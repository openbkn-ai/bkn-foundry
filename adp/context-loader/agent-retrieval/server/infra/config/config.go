// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package config provides application configuration loading and management.
package config

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"

	"github.com/creasty/defaults"
	bknotel "github.com/openbkn-ai/bkn-foundry/comm-go/otel"
	"github.com/spf13/viper"
	yaml "gopkg.in/yaml.v3"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/logger"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/telemetry"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/utils"
)

// Config configuration
type Config struct {
	Project              Project                `yaml:"project"`
	OAuth                OAuthConfig            `yaml:"oauth"`
	BknBackend           PrivateBaseConfig      `yaml:"bkn_backend"`
	OntologyQuery        PrivateBaseConfig      `yaml:"ontology_query"`
	Vega                 PrivateBaseConfig      `yaml:"vega"`                 // Vega data-catalog backend; no caller left since run_sql and the resource tools were removed
	OperatorIntegration  PrivateBaseConfig      `yaml:"operator_integration"` // Execution Factory; read only by the Professional assembly
	BknSafe              PrivateBaseConfig      `yaml:"bkn_safe"`             // bkn-safe auth service (AppKey verification)
	Auth                 AuthorizationConfig    `yaml:"auth"`                 // KN retrieval authorization configuration
	RedisConfig          RedisConfig            `yaml:"redis"`
	Logger               interfaces.Logger      `yaml:"-"`
	ConceptSearchConfig  KnConceptSearchConfig  `yaml:"concept_search_config"`  // Knowledge network concept search configuration
	InstanceSearchConfig KnInstanceSearchConfig `yaml:"instance_search_config"` // Semantic instance retrieval configuration
	Observability        ObservabilityConfig    `yaml:"-"`
	OTelProviders        *bknotel.Providers     `yaml:"-"`
	// New configuration - knowledge rearrangement and retrieval related.
	MFModelAPI PrivateBaseConfig `yaml:"mf_model_api"` // MF-Model API unified service configuration.
	// ExtraListeners holds the ports of the extra listeners an edition has
	// registered (extension/listener), keyed by listener name. A registered
	// listener without an entry here, or with port 0, is not started.
	ExtraListeners map[string]ExtraListenerConfig `yaml:"extra_listeners"`
	// PermissionRequest controls the Studio links attached to permission guidance.
	PermissionRequest PermissionRequestConfig `yaml:"permission_request"`
}

// ExtraListenerConfig is the deployment's setting for one extra listener.
type ExtraListenerConfig struct {
	// Port to listen on; 0 or unset leaves the listener off.
	Port int `yaml:"port"`
}

// PermissionRequestConfig describes where a user requests more access in Studio.
//
// The switch is Disabled rather than Enabled on purpose: defaults are applied
// again when the secret file is loaded, which would turn an explicit
// "enabled: false" back into the default true.
type PermissionRequestConfig struct {
	// Disabled drops the request links, e.g. for a Community deployment whose
	// Studio has no permission-request flow. The guidance itself stays.
	Disabled bool `yaml:"disabled" env:"CONTEXT_LOADER_PERMISSION_REQUEST_DISABLED"`
	// PathTemplate is the Studio route, relative to the host the caller used.
	// Placeholders: {kn_id}, {ot_id} and {scope_code} (1 grant, 2 row filter,
	// 3 property access). The dialog prefill values (operations or properties,
	// reason, source=agent) are appended to it.
	PathTemplate string `yaml:"path_template" env:"CONTEXT_LOADER_PERMISSION_REQUEST_PATH_TEMPLATE" default:"/studio/knowledge-network/workspace/{kn_id}/object-types/{ot_id}/detail?requestPermission={scope_code}"`
}

// AuthorizationConfig controls context-loader authorization request batching.
// The chunk size bounds one Safe request, not the number of candidates a
// business request may contain.
type AuthorizationConfig struct {
	ResourceFilterChunkSize int `yaml:"resource_filter_chunk_size" env:"CONTEXT_LOADER_RESOURCE_FILTER_CHUNK_SIZE" default:"200"`
}

// ObservabilityConfig trace configuration
type ObservabilityConfig struct {
	bknotel.OtelConfig `mapstructure:",squash"`

	TraceType                telemetry.ExporterType `mapstructure:"traceType"`
	TraceEnabled             bool                   `mapstructure:"traceEnabled"`
	TraceProvider            string                 `mapstructure:"traceProvider"`
	LogEnabled               bool                   `mapstructure:"logEnabled"`
	HttpTraceFeedIngesterURL string                 `mapstructure:"httpTraceFeedIngesterUrl"` //nolint:staticcheck // Kept for configuration compatibility.
	GrpcTraceFeedIngesterURL string                 `mapstructure:"grpcTraceFeedIngesterUrl"`
}

// Project configuration
type Project struct {
	Host        string              `yaml:"host"`
	Port        int                 `yaml:"port"`
	Language    string              `yaml:"language"`
	LoggerLevel int                 `yaml:"logger_level"`
	Name        string              `yaml:"name" default:"agent-retrieval"`
	MachineID   string              `yaml:"machine_id"`
	PodID       string              `yaml:"pod_id" default:"DEFAULT_POD_ID"`
	Debug       bool                `yaml:"debug"`
	CommitInfo  utils.GitCommitInfo `yaml:"-"`
}

// GetLogger gets logger
func (conf *Config) GetLogger() interfaces.Logger {
	if conf.Logger == nil {
		return logger.DefaultLogger()
	}
	return conf.Logger
}

// OAuthConfig OAuth connection info
type OAuthConfig struct {
	PublicBaseConfig `yaml:",inline"`
	AdminHost        string `yaml:"admin_host"`
	AdminPort        int    `yaml:"admin_port"`
	AdminProtocol    string `yaml:"admin_protocol"`
	AdminPrefix      string `yaml:"admin_prefix"`
	AdminBasePath    string `yaml:"admin_base_path"`
}

// PublicBaseConfig public base configuration
type PublicBaseConfig struct {
	PublicHost     string `yaml:"public_host"`
	PublicPort     int    `yaml:"public_port"`
	PublicProtocol string `yaml:"public_protocol"`
}

// PrivateBaseConfig private base configuration
type PrivateBaseConfig struct {
	PrivateHost     string `yaml:"private_host"`
	PrivatePort     int    `yaml:"private_port"`
	PrivateProtocol string `yaml:"private_protocol"`
	PrivateBasePath string `yaml:"private_base_path"`
}

func buildServiceURL(protocol, host string, port int, basePath, servicePath string) string {
	var buf strings.Builder
	buf.WriteString(protocol)
	buf.WriteString("://")
	buf.WriteString(host)
	if port != 0 && (protocol != "https" || port != 443) && (protocol != "http" || port != 80) {
		fmt.Fprintf(&buf, ":%d", port)
	}
	basePath = strings.TrimRight(basePath, "/")
	if basePath != "" && !strings.HasPrefix(basePath, "/") {
		basePath = "/" + basePath
	}
	buf.WriteString(basePath)
	if servicePath != "" && !strings.HasPrefix(servicePath, "/") {
		servicePath = "/" + servicePath
	}
	buf.WriteString(servicePath)
	return buf.String()
}

// BuildURL builds the full base URL for a private service endpoint.
func (c *PrivateBaseConfig) BuildURL(servicePath string) string {
	return buildServiceURL(c.PrivateProtocol, c.PrivateHost, c.PrivatePort, c.PrivateBasePath, servicePath)
}

// BuildAdminURL builds the full base URL for the OAuth admin endpoint.
func (c *OAuthConfig) BuildAdminURL() string {
	return buildServiceURL(c.AdminProtocol, c.AdminHost, c.AdminPort, c.AdminBasePath, c.AdminPrefix)
}

// OpenSearchConfig OpenSearch configuration
type OpenSearchConfig struct {
	Protocol string `yaml:"protocol"`
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	UserName string `yaml:"user"`
	Password string `yaml:"password"`
}

// KnConceptSearchConfig knowledge network concept search configuration
type KnConceptSearchConfig struct {
	ConceptRecallSize int `yaml:"concept_recall_size"` // Concept rough recall size
	KnnKValue         int `yaml:"knn_k"`               // knn k value
	// SchemaReadTimeoutMS bounds each selected object type's schema read in
	// search_schema. A read that has not answered by then keeps its object type
	// without properties instead of holding the whole search (#1906). It also
	// bounds the one read of the network's value types; when that has not
	// answered, properties keep value_type and enums are not expanded.
	SchemaReadTimeoutMS int `yaml:"schema_read_timeout_ms" env:"CONTEXT_LOADER_SCHEMA_READ_TIMEOUT_MS" default:"5000"`
	// EnumExpandLimit is the most enum items search_schema lists on a property. A larger enum
	// gives its value type and item count, and enum_query looks items up in it.
	EnumExpandLimit int `yaml:"enum_expand_limit" default:"50"`
	// WideObjectTypeProperties is how many data properties an object type may have and still be
	// given in full by search_schema under field_scope=relevant.
	WideObjectTypeProperties int `yaml:"wide_object_type_properties" default:"20"`
	// RelevantPropertiesPerObjectType is the most properties found relevant to the query that a
	// narrowed object type gives in full, besides its primary keys.
	RelevantPropertiesPerObjectType int `yaml:"relevant_properties_per_object_type" default:"12"`
	// WideObjectTypePropertiesWithoutVectors replaces WideObjectTypeProperties when the deployment
	// has no default small model. The property search then matches words only, which misses most
	// properties a question means but does not name, so narrowing waits for a much wider object type.
	WideObjectTypePropertiesWithoutVectors int `yaml:"wide_object_type_properties_without_vectors" default:"100"`
}

// KnInstanceSearchConfig holds the deployment-calibrated knobs of semantic instance retrieval.
type KnInstanceSearchConfig struct {
	// MinRerankerScore drops instances the reranker scored below it, and returns nothing at all when
	// no candidate clears the bar. 0 (the default) leaves the gate off.
	//
	// It lives in deployment config rather than in the tool contract because the number does not
	// travel: measured on two of our own environments, "clearly relevant" tops out near 0.16 on one
	// and 0.74 on the other for the same kind of query. A caller cannot know which deployment it is
	// talking to, so it cannot pick this value; whoever calibrated the deployment can.
	MinRerankerScore float64 `yaml:"min_reranker_score"`
	// MinObjectTypeScoreRatio skips an object type whose concept-recall score is below this fraction
	// of the best-scoring object type of the same recall, before instance recall issues a query for
	// it. 0 (the default) leaves the pre-filter off.
	//
	// Off by default for want of a portable value: concept recall has already kept only its best
	// matches, so the spread among survivors is narrow — the worst one scored 0.21 and 0.27 of the
	// best on two of our own networks. A ratio that trims one of them barely touches the other.
	//
	// Those two numbers were measured when the concept-recall score was raw BM25. It is the
	// reranker's 0..1 relevance now, so a deployment that did calibrate this value has to measure
	// again — the ratios are not comparable across the two scales.
	//
	// Worse, both scales can reach this threshold in one deployment: enable_rerank=false leaves
	// object types on the coarse BM25 score and enable_rerank=true replaces it with the reranker's,
	// so the same ratio filters the two request paths with different strength. Calibrate against the
	// path the callers actually use.
	MinObjectTypeScoreRatio float64 `yaml:"min_object_type_score_ratio"`
	// SpellingLookupTimeoutMS bounds the spelling sources' answer (the glossary) before instance
	// recall expands a question. Every instance search waits for it, so it is short; a source that
	// has not answered leaves the question unexpanded.
	SpellingLookupTimeoutMS int `yaml:"spelling_lookup_timeout_ms" default:"1000"`
	// SpellingQueryBudgetMS is how long the spelling queries of one request may take together. At
	// the deadline the ones still waiting or running are cancelled and recall answers with what came
	// back; the answer's expansion counts them as unfinished_queries. Negative turns the bound off.
	SpellingQueryBudgetMS int `yaml:"spelling_query_budget_ms" default:"3000"`
}

// MFModelAPI configuration uses a unified PrivateBaseConfig structure.

// SetMachineID sets machine ID
func (conf *Project) SetMachineID() {
	// Generate MachineID
	if conf.MachineID == "" {
		mid := os.Getenv(conf.PodID)
		if mid == "" {
			mid, _ = os.Hostname()
			// Empty is allowed
			mid = utils.MD5(mid)
			mid = mid[:8]
		}
		conf.MachineID = mid
	}
}

// GetMachineID gets machine ID
func (conf *Project) GetMachineID() string {
	return conf.MachineID
}

var (
	once         sync.Once
	configLoader *Config
)

// NewConfigLoader gets configuration
func NewConfigLoader() *Config {
	once.Do(func() {
		profileDir := os.Getenv("CONFIG_PROFILE")
		var configFilePath, secretFilePath string
		if profileDir != "" {
			configFilePath = filepath.Join(profileDir, "agent-retrieval.yaml")
			secretFilePath = filepath.Join(profileDir, "agent-retrieval-secret.yaml")
		} else {
			configFilePath = "/sysvol/config/agent-retrieval.yaml"
			secretFilePath = "/sysvol/secret/agent-retrieval-secret.yaml"
		}

		// Set default configuration
		configLoader = &Config{}
		err := configLoader.localConfig(configFilePath)
		if err != nil {
			log.Panicln("Error: load local config failed: ", err)
			return
		}
		err = configLoader.localConfig(secretFilePath)
		if err != nil {
			log.Panicln("Error: load local secret failed: ", err)
			return
		}
		// Initialize observability related configuration
		configLoader.initOTelAndLog()
		// Set machine ID
		configLoader.Project.SetMachineID()
		overrideWithEnv(configLoader)
	})
	return configLoader
}

func (conf *Config) localConfig(path string) (err error) {
	err = defaults.Set(conf)
	if err != nil {
		return
	}

	file, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return
	}
	err = yaml.Unmarshal(file, conf)
	return
}

// overrideWithEnv automatically traverses struct, using reflection to override with env variables based on tags
func overrideWithEnv(cfg any) {
	v := reflect.ValueOf(cfg).Elem() // Get pointer to struct
	t := v.Type()

	for i := 0; i < v.NumField(); i++ {
		field := v.Field(i)
		fieldType := t.Field(i)

		if field.Kind() == reflect.Struct {
			// Recursively handle nested struct
			overrideWithEnv(field.Addr().Interface())
			continue
		}

		// Get env tag of field
		envTag := fieldType.Tag.Get("env")
		if envTag == "" {
			continue // Skip if env tag is not defined
		}

		// Check if env variable exists
		envValue, exists := os.LookupEnv(envTag)
		if !exists {
			continue // Skip if env key does not exist
		}

		// If key exists but value is empty, set field to zero value of type
		if envValue == "" {
			field.Set(reflect.Zero(field.Type()))
			continue
		}

		// Use reflection to set field value directly, type match required
		//nolint:exhaustive // Only handle String/Int/Bool, other types are skipped by default.
		switch field.Kind() {
		case reflect.String:
			field.SetString(envValue)
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			intValue, err := strconv.ParseInt(envValue, 10, 64)
			if err == nil {
				field.SetInt(intValue)
			}
		case reflect.Bool:
			boolValue, err := strconv.ParseBool(envValue)
			if err == nil {
				field.SetBool(boolValue)
			}
		default:
			// Unsupported types are skipped directly and no longer panic.
		}
	}
}

// Load & Initialize observability related configuration
func (conf *Config) initOTelAndLog() {
	// Initialize logger
	level := logger.Level(configLoader.Project.LoggerLevel)
	if configLoader.Project.Debug {
		level = logger.LevelDebug
	}

	// Load configuration file
	viper.SetConfigName("observability")
	viper.SetConfigType("yaml")
	if profileDir := os.Getenv("CONFIG_PROFILE"); profileDir != "" {
		viper.AddConfigPath(profileDir)
	} else {
		viper.AddConfigPath("/sysvol/config/")
	}
	if err := viper.ReadInConfig(); err != nil {
		panic(err)
	}
	if err := viper.Unmarshal(&conf.Observability); err != nil {
		panic(err)
	}

	otelConfig := conf.Observability.toOTelConfig(conf.Project.Name)
	providers, err := bknotel.InitOTel(context.Background(), &otelConfig)
	if err != nil {
		panic(err)
	}
	conf.Observability.OtelConfig = otelConfig
	conf.OTelProviders = providers

	// Initialize logger
	if otelConfig.Log.Enabled {
		configLoader.Logger = telemetry.NewSamplerLogger(logger.NewLogger(level, logger.MaxCalldepth))
		return
	}
	configLoader.Logger = logger.NewLogger(level, logger.DefaultCalldepth)
}

func (conf ObservabilityConfig) toOTelConfig(serviceName string) bknotel.OtelConfig {
	otelConfig := conf.OtelConfig
	if otelConfig.ServiceName == "" {
		otelConfig.ServiceName = serviceName
	}
	if otelConfig.ServiceVersion == "" {
		otelConfig.ServiceVersion = "1.0.0"
	}
	if otelConfig.Environment == "" {
		otelConfig.Environment = "production"
	}
	if otelConfig.OTLPEndpoint == "" {
		otelConfig.OTLPEndpoint = conf.otelEndpoint()
	}
	if conf.TraceEnabled {
		otelConfig.Trace.Enabled = true
	}
	if conf.LogEnabled {
		otelConfig.Log.Enabled = true
	}
	otelConfig.SetDefaults(otelConfig.ServiceName, otelConfig.ServiceVersion)
	return otelConfig
}

func (conf ObservabilityConfig) otelEndpoint() string {
	if conf.TraceProvider == "http" && conf.HttpTraceFeedIngesterURL != "" {
		return strings.TrimPrefix(strings.TrimPrefix(conf.HttpTraceFeedIngesterURL, "http://"), "https://")
	}
	if conf.GrpcTraceFeedIngesterURL != "" {
		return conf.GrpcTraceFeedIngesterURL
	}
	return ""
}
