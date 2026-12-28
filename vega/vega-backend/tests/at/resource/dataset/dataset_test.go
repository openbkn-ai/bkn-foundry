// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package dataset

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"

	"vega-backend-tests/at/resource/helpers"
	"vega-backend-tests/at/setup"
	"vega-backend-tests/testutil"
)

const embeddingModelEnv = "VEGA_TEST_EMBEDDING_MODEL_ID"

// ========== 辅助函数 ==========

// generateUniqueName 生成唯一名称
func generateUniqueName(prefix string) string {
	suffix := rand.Intn(10000)
	return fmt.Sprintf("%s-%d-%d", prefix, time.Now().Unix(), suffix)
}

// buildDatasetResourcePayload 构建dataset资源payload
func buildDatasetResourcePayload() map[string]any {
	return map[string]any{
		"catalog_id":        "default",
		"name":              generateUniqueName("test-dataset-full"),
		"tags":              []string{"test", "dataset"},
		"description":       "测试数据集资源",
		"category":          "dataset",
		"status":            "active",
		"source_identifier": "at_db",
		"schema_definition": []map[string]any{
			{"name": "id", "type": "string", "display_name": "ID", "original_name": "id", "description": "唯一标识符"},
			{"name": "recorded_at", "type": "integer", "display_name": "时间戳", "original_name": "recorded_at", "description": "事件发生时间"},
			{"name": "name", "type": "text", "display_name": "名称", "original_name": "name", "description": "用户名称", "features": []map[string]any{
				{
					"name":         "keyword_name",
					"display_name": "关键词名称",
					"feature_type": "keyword",
					"description":  "用户名称的关键词表示",
					"is_default":   true,
					"is_native":    true,
					"config": map[string]any{
						"ignore_above": 1024,
					},
				},
				{
					"name":         "fulltext_name",
					"display_name": "全文名称",
					"feature_type": "fulltext",
					"description":  "用户名称的全文表示",
					"is_default":   true,
					"is_native":    true,
					"config": map[string]any{
						"analyzer": "standard",
					},
				},
			}},
			{"name": "age", "type": "integer", "display_name": "年龄", "original_name": "age", "description": "用户年龄"},
			{"name": "email", "type": "text", "display_name": "邮箱", "original_name": "email", "description": "用户邮箱"},
			{"name": "active", "type": "boolean", "display_name": "是否激活", "original_name": "active", "description": "用户是否激活"},
			{"name": "tags", "type": "string", "display_name": "标签", "original_name": "tags", "description": "用户标签"},
			{"name": "content", "type": "text", "display_name": "用户内容", "original_name": "content"},
		},
	}
}

func datasetVectorField(name, modelID string) map[string]any {
	return map[string]any{
		"name": name,
		"type": "vector",
		"features": []map[string]any{{
			"name":         name,
			"feature_type": "vector",
			"config":       map[string]any{"embedding_model": modelID},
		}},
	}
}

func datasetVectorDimension(client *testutil.HTTPClient, resourceID, fieldName string) int {
	resp := client.GET("/api/vega-backend/v1/resources/" + resourceID)
	So(resp.StatusCode, ShouldEqual, http.StatusOK)
	var result struct {
		Entries []struct {
			Schema []struct {
				Name     string `json:"name"`
				Features []struct {
					Type   string `json:"feature_type"`
					Config struct {
						Dimension int `json:"dimension"`
					} `json:"config"`
				} `json:"features"`
			} `json:"schema_definition"`
		} `json:"entries"`
	}
	So(json.Unmarshal(resp.RawBody, &result), ShouldBeNil)
	So(result.Entries, ShouldHaveLength, 1)
	for _, field := range result.Entries[0].Schema {
		if field.Name != fieldName {
			continue
		}
		for _, feature := range field.Features {
			if feature.Type == "vector" {
				return feature.Config.Dimension
			}
		}
	}
	return 0
}

// buildDatasetResourcePayloadWithName 构建指定名称的dataset资源payload
func buildDatasetResourcePayloadWithName(name string) map[string]any {
	payload := buildDatasetResourcePayload()
	payload["name"] = name
	return payload
}

// extractFromEntriesResponse 从响应中提取资源数据
func extractFromEntriesResponse(resp testutil.HTTPResponse) map[string]any {
	if resp.Body != nil {
		if entries, ok := resp.Body["entries"].([]any); ok {
			if len(entries) > 0 {
				if entry, ok := entries[0].(map[string]any); ok {
					return entry
				}
			}
		}
	}
	return nil
}

// buildDatasetDocumentPayload 构建dataset文档payload
func buildDatasetDocumentPayload() map[string]any {
	return map[string]any{
		"recorded_at": time.Now().UnixMilli(),
		"name":        "Test User",
		"age":         30,
		"content":     "Test content",
	}
}

// generateVector 生成指定维度的向量
func generateVector(dims int) []float64 {
	vector := make([]float64, dims)
	for i := range vector {
		vector[i] = rand.Float64()*2 - 1 // 生成 [-1, 1] 范围内的随机数
	}
	return vector
}

// createTestCatalog 按 AT 配置创建启用的目录并返回其 ID。
func createTestCatalog(client *testutil.HTTPClient, config setup.MariaDBConfig) string {
	catalogPayload := helpers.NewMariaDBCatalogBuilder(config).BuildCreatePayload()
	catalogPayload["name"] = generateUniqueName("test-dataset-catalog")
	catalogPayload["description"] = "测试dataset catalog"
	catalogPayload["tags"] = []string{"test", "dataset", "catalog"}
	catalogPayload["enabled"] = true
	catalogResp := client.POST("/api/vega-backend/v1/catalogs", catalogPayload)
	So(catalogResp.StatusCode, ShouldEqual, http.StatusCreated)
	So(catalogResp.Body["id"], ShouldNotBeEmpty)
	catalogID := catalogResp.Body["id"].(string)
	return catalogID
}

// deleteTestResourceAndCatalog 清理测试用的resource和catalog
func deleteTestResourceAndCatalog(client *testutil.HTTPClient, t *testing.T, resourceIDs []string, catalogID string) {
	t.Logf("清理资源IDs: %v, catalog: %s", resourceIDs, catalogID)
	// 先删除resourceIDs中的所有资源
	for _, resourceID := range resourceIDs {
		deleteResp := client.DELETE("/api/vega-backend/v1/resources/" + resourceID)
		if deleteResp.StatusCode != http.StatusOK && deleteResp.StatusCode != http.StatusNoContent {
			t.Logf("清理资源失败 %s: %d, 响应体: %v", resourceID, deleteResp.StatusCode, deleteResp.Body)
		}
	}

	// 再删除catalog
	deleteResp := client.DELETE("/api/vega-backend/v1/catalogs/" + catalogID)
	if deleteResp.StatusCode != http.StatusOK && deleteResp.StatusCode != http.StatusNoContent {
		t.Logf("清理catalog失败 %s: %d, 响应体: %v", catalogID, deleteResp.StatusCode, deleteResp.Body)
	}
}

// TestDatasetResourceCreateAndQuery Dataset资源创建和查询AT测试
// 测试编号前缀: DS1xx (Dataset Create and Query)
func TestDatasetResourceCreateAndQuery(t *testing.T) {
	Convey("Dataset资源创建AT测试 - 初始化", t, func() {
		// 加载测试配置
		var err error
		config, err := setup.LoadTestConfig()
		So(err, ShouldBeNil)
		So(config, ShouldNotBeNil)

		// 创建HTTP客户端
		client := testutil.NewHTTPClient(config.VegaBackend.BaseURL)

		// 验证服务可用性
		err = client.CheckHealth()
		So(err, ShouldBeNil)
		t.Logf("✓ AT测试环境就绪，VEGA Manager: %s", config.VegaBackend.BaseURL)

		// 创建测试用的catalog
		catalogID := createTestCatalog(client, config.TargetMariaDB)
		resourceIDs := []string{}

		// ========== 正向测试（DS101-DS120） ==========

		Convey("DS101: 创建dataset资源", func() {
			payload := buildDatasetResourcePayload()
			payload["catalog_id"] = catalogID
			resp := client.POST("/api/vega-backend/v1/resources", payload)
			So(resp.StatusCode, ShouldEqual, http.StatusCreated)
			So(resp.Body["id"], ShouldNotBeEmpty)
			resourceIDs = append(resourceIDs, resp.Body["id"].(string))
		})

		Convey("DS102: 创建后立即查询", func() {
			payload := buildDatasetResourcePayload()
			payload["catalog_id"] = catalogID
			createResp := client.POST("/api/vega-backend/v1/resources", payload)
			So(createResp.StatusCode, ShouldEqual, http.StatusCreated)
			resourceID := createResp.Body["id"].(string)
			resourceIDs = append(resourceIDs, resourceID)

			// 立即查询
			getResp := client.GET("/api/vega-backend/v1/resources/" + resourceID)
			So(getResp.StatusCode, ShouldEqual, http.StatusOK)
			resource := extractFromEntriesResponse(getResp)
			So(resource, ShouldNotBeNil)
			So(resource["category"], ShouldEqual, "dataset")
			So(resource["id"], ShouldEqual, resourceID)
			So(resource["name"], ShouldEqual, payload["name"])
		})

		Convey("DS103: 获取不存在的resource", func() {
			resp := client.GET("/api/vega-backend/v1/resources/non-existent-id-12345")
			So(resp.StatusCode, ShouldEqual, http.StatusNotFound)
		})

		Convey("DS104: 列表查询 - 按category过滤dataset", func() {
			// 创建1个dataset resource
			payload := buildDatasetResourcePayload()
			payload["catalog_id"] = catalogID
			createResp := client.POST("/api/vega-backend/v1/resources", payload)
			So(createResp.StatusCode, ShouldEqual, http.StatusCreated)
			resourceIDs = append(resourceIDs, createResp.Body["id"].(string))

			// 查询dataset类型
			datasetResp := client.GET("/api/vega-backend/v1/resources?category=dataset&offset=0&limit=10")
			So(datasetResp.StatusCode, ShouldEqual, http.StatusOK)

			if datasetResp.Body != nil && datasetResp.Body["entries"] != nil {
				entries := datasetResp.Body["entries"].([]any)
				So(len(entries), ShouldBeGreaterThanOrEqualTo, 1)
			}
		})

		Convey("DS105: 创建dataset资源 - JSON 字段保存对象", func() {
			payload := map[string]any{
				"catalog_id":        catalogID,
				"name":              generateUniqueName("test-dataset-object-field"),
				"category":          "dataset",
				"connector_type":    "mariadb",
				"description":       "测试包含 JSON 字段的数据集",
				"tags":              []string{"test", "dataset", "object"},
				"source_identifier": "at_db",
				"schema_definition": []map[string]any{
					{"name": "id", "type": "string"},
					{"name": "name", "type": "text"},
					{"name": "user_info", "type": "json"},
				},
			}

			// 创建资源
			resp := client.POST("/api/vega-backend/v1/resources", payload)
			So(resp.StatusCode, ShouldEqual, http.StatusCreated)
			So(resp.Body["id"], ShouldNotBeEmpty)
			resourceIDs = append(resourceIDs, resp.Body["id"].(string))

			// 验证创建的资源
			resourceID := resp.Body["id"].(string)
			getResp := client.GET("/api/vega-backend/v1/resources/" + resourceID)
			So(getResp.StatusCode, ShouldEqual, http.StatusOK)

			resource := extractFromEntriesResponse(getResp)
			So(resource, ShouldNotBeNil)
			So(resource["id"], ShouldEqual, resourceID)
			So(resource["name"], ShouldEqual, payload["name"])

			// 写入包含 JSON 对象的文档
			docPayload := map[string]any{
				"id":   "obj-123",
				"name": "Test Object User",
				"user_info": map[string]any{
					"age":   30,
					"email": "test@example.com",
					"address": map[string]any{
						"city": "New York",
						"zip":  "10001",
					},
				},
			}
			client.SetHeader("X-HTTP-Method-Override", "POST")
			createDocResp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", []map[string]any{docPayload})
			So(createDocResp.StatusCode, ShouldEqual, http.StatusCreated)
			So(createDocResp.Body["ids"], ShouldNotBeEmpty)

			// 验证文档创建成功
			ids, ok := createDocResp.Body["ids"].([]interface{})
			So(ok, ShouldBeTrue)
			So(len(ids), ShouldBeGreaterThan, 0)
		})

		Convey("DS106: 创建dataset资源 - object数据类型，自定定义是嵌套，非 object", func() {
			payload := map[string]any{
				"catalog_id":        catalogID,
				"name":              generateUniqueName("test-dataset-specific-schema"),
				"category":          "dataset",
				"source_identifier": "at_db",
				"schema_definition": []map[string]any{
					{"name": "id", "type": "string"},
					{"name": "name", "type": "text"},
					{"name": "address.a", "type": "text"},
					{"name": "address.b", "type": "text"},
				},
			}

			// 创建资源
			createResp := client.POST("/api/vega-backend/v1/resources", payload)
			So(createResp.StatusCode, ShouldEqual, http.StatusCreated)
			So(createResp.Body["id"], ShouldNotBeEmpty)
			resourceIDs = append(resourceIDs, createResp.Body["id"].(string))

			// 验证创建的资源
			resourceID := createResp.Body["id"].(string)
			getResp := client.GET("/api/vega-backend/v1/resources/" + resourceID)
			So(getResp.StatusCode, ShouldEqual, http.StatusOK)

			resource := extractFromEntriesResponse(getResp)
			So(resource, ShouldNotBeNil)
			So(resource["id"], ShouldEqual, resourceID)

			// 写入文档
			docPayload := map[string]any{
				"id":   "123456",
				"name": "Test User",
				"address": map[string]any{
					"a": "123 Main St",
					"b": "Anytown, USA",
				},
			}
			client.SetHeader("X-HTTP-Method-Override", "POST")
			createDocResp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", []map[string]any{docPayload})
			So(createDocResp.StatusCode, ShouldEqual, http.StatusCreated)
			So(createDocResp.Body["ids"], ShouldNotBeEmpty)
			ids, ok := createDocResp.Body["ids"].([]interface{})
			So(ok, ShouldBeTrue)
			So(len(ids), ShouldBeGreaterThan, 0)
			//docID := ids[0].(string)

			// 通过字符串 id 的等值查询验证写入的文档
			client.SetHeader("X-HTTP-Method-Override", "GET")
			getDocResp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", map[string]any{
				"offset": 0,
				"limit":  10,
				"filter_condition": map[string]any{
					"operation": "eq",
					"field":     "id",
					"value":     "123456",
				},
				"output_fields": []string{"id", "name", "address"},
				"need_total":    false,
			})
			client.RemoveHeader("X-HTTP-Method-Override")
			So(getDocResp.StatusCode, ShouldEqual, http.StatusOK)
			So(getDocResp.Body["entries"], ShouldNotBeNil)
			entries := getDocResp.Body["entries"].([]any)
			So(len(entries), ShouldBeGreaterThan, 0)
			doc := entries[0].(map[string]any)
			So(doc["id"], ShouldEqual, "123456")
			So(doc["name"], ShouldEqual, "Test User")
			So(doc["address"], ShouldNotBeEmpty)
			address := doc["address"].(map[string]any)
			So(address["a"], ShouldEqual, "123 Main St")
			So(address["b"], ShouldEqual, "Anytown, USA")

			// 通过 text 类型的 name 查询验证写入的文档
			client.SetHeader("X-HTTP-Method-Override", "GET")
			getDocByNameResp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", map[string]any{
				"offset": 0,
				"limit":  10,
				"filter_condition": map[string]any{
					"operation": "match",
					"field":     "name",
					"value":     "Test User",
				},
				"output_fields": []string{"_id", "name", "address"},
				"need_total":    false,
			})
			client.RemoveHeader("X-HTTP-Method-Override")
			So(getDocByNameResp.StatusCode, ShouldEqual, http.StatusOK)
			So(getDocByNameResp.Body["entries"], ShouldNotBeNil)
			entriesByName := getDocByNameResp.Body["entries"].([]any)
			So(len(entriesByName), ShouldBeGreaterThan, 0)
			docByName := entriesByName[0].(map[string]any)
			So(docByName["name"], ShouldEqual, "Test User")
		})

		Convey("DS107: 指定ID创建dataset资源", func() {
			payload := buildDatasetResourcePayload()
			payload["catalog_id"] = catalogID
			specificID := generateUniqueName("test-dataset-specific-id")
			payload["id"] = specificID
			createResp := client.POST("/api/vega-backend/v1/resources", payload)
			So(createResp.StatusCode, ShouldEqual, http.StatusCreated)
			resourceIDs = append(resourceIDs, createResp.Body["id"].(string))

			// 立即查询
			getResp := client.GET("/api/vega-backend/v1/resources/" + specificID)
			So(getResp.StatusCode, ShouldEqual, http.StatusOK)
			resource := extractFromEntriesResponse(getResp)
			So(resource, ShouldNotBeNil)
		})

		Convey("DS108: 测试 VEGA 类型与 OpenSearch 类型的转换", func() {
			modelID := strings.TrimSpace(os.Getenv(embeddingModelEnv))
			if modelID == "" {
				So(fmt.Errorf("请通过 %s 指定验收环境中已登记的 embedding 模型 ID", embeddingModelEnv), ShouldBeNil)
			}
			// 构建包含各种类型的 dataset 资源
			payload := map[string]any{
				"catalog_id":        catalogID,
				"name":              generateUniqueName("test-dataset-types"),
				"tags":              []string{"test", "dataset", "types"},
				"description":       "测试各种类型的数据集",
				"category":          "dataset",
				"status":            "active",
				"source_identifier": "at_db",
				"schema_definition": []map[string]any{
					{"name": "id", "type": "integer", "display_name": "整数ID", "original_name": "id", "description": "整数类型"},
					{"name": "uid", "type": "unsigned integer", "display_name": "无符号整数", "original_name": "uid", "description": "无符号整数类型"},
					{"name": "score", "type": "float", "display_name": "浮点数", "original_name": "score", "description": "浮点数类型"},
					{"name": "price", "type": "decimal", "display_name": "小数", "original_name": "price", "description": "小数类型",
						"attributes": map[string]any{"precision": 10, "scale": 2}},
					{"name": "name", "type": "string", "display_name": "字符串", "original_name": "name", "description": "字符串类型"},
					{"name": "created_at", "type": "datetime", "display_name": "日期时间", "original_name": "created_at", "description": "日期时间类型"},
					{"name": "event_time", "type": "time", "display_name": "时间", "original_name": "event_time", "description": "时间类型"},
					{"name": "metadata", "type": "json", "display_name": "JSON", "original_name": "metadata", "description": "JSON类型"},
					{"name": "location", "type": "point", "display_name": "地理位置", "original_name": "location", "description": "地理位置点类型"},
					{"name": "area", "type": "shape", "display_name": "地理形状", "original_name": "area", "description": "地理形状类型"},
					datasetVectorField("embedding", modelID),
				},
			}

			// 创建 dataset 资源
			createResp := client.POST("/api/vega-backend/v1/resources", payload)
			So(createResp.StatusCode, ShouldEqual, http.StatusCreated)
			resourceID := createResp.Body["id"].(string)
			resourceIDs = append(resourceIDs, resourceID)
			So(datasetVectorDimension(client, resourceID, "embedding"), ShouldBeGreaterThan, 0)
		})

		// ========== 反向测试（DS121-DS127） ==========

		Convey("DS121: 重复的resource名称", func() {
			fixedName := generateUniqueName("duplicate-dataset")
			payload1 := buildDatasetResourcePayloadWithName(fixedName)
			payload1["catalog_id"] = catalogID

			// 第一次创建
			resp1 := client.POST("/api/vega-backend/v1/resources", payload1)
			So(resp1.StatusCode, ShouldEqual, http.StatusCreated)
			resourceIDs = append(resourceIDs, resp1.Body["id"].(string))

			// 第二次创建相同名称
			payload2 := buildDatasetResourcePayloadWithName(fixedName)
			payload2["catalog_id"] = catalogID
			resp2 := client.POST("/api/vega-backend/v1/resources", payload2)
			So(resp2.StatusCode, ShouldEqual, http.StatusConflict)
		})

		Convey("DS122: 缺少必填字段 - name", func() {
			payload := map[string]any{
				"catalog_id":     catalogID,
				"category":       "dataset",
				"connector_type": "mariadb",
			}
			resp := client.POST("/api/vega-backend/v1/resources", payload)
			So(resp.StatusCode, ShouldEqual, http.StatusBadRequest)
		})

		// 清理资源
		deleteTestResourceAndCatalog(client, t, resourceIDs, catalogID)
	})
}

// TestDatasetResourceUpdate Dataset资源更新AT测试
// 测试编号前缀: DS3xx
func TestDatasetResourceUpdate(t *testing.T) {
	Convey("Dataset资源更新AT测试 - 初始化", t, func() {
		var err error
		config, err := setup.LoadTestConfig()
		So(err, ShouldBeNil)

		client := testutil.NewHTTPClient(config.VegaBackend.BaseURL)
		err = client.CheckHealth()
		So(err, ShouldBeNil)

		// 创建测试用的catalog
		catalogID := createTestCatalog(client, config.TargetMariaDB)
		resourceIDs := []string{}

		createDataset := func() (string, map[string]any) {
			payload := map[string]any{
				"catalog_id": catalogID,
				"name":       generateUniqueName("test-dataset-update"),
				"category":   "dataset",
				"schema_definition": []map[string]any{
					{"name": "id", "type": "integer", "original_name": "id", "filterable": false},
				},
			}
			createResp := client.POST("/api/vega-backend/v1/resources", payload)
			So(createResp.StatusCode, ShouldEqual, http.StatusCreated)
			resourceID := createResp.Body["id"].(string)
			resourceIDs = append(resourceIDs, resourceID)

			getResp := client.GET("/api/vega-backend/v1/resources/" + resourceID)
			So(getResp.StatusCode, ShouldEqual, http.StatusOK)
			resource := extractFromEntriesResponse(getResp)
			So(resource, ShouldNotBeNil)
			return resourceID, resource
		}

		Convey("DS301: 更新dataset资源名称", func() {
			resourceID, resourceData := createDataset()
			newName := generateUniqueName("updated-dataset")
			updatePayload := helpers.BuildUpdatePayload(resourceData, map[string]any{
				"name": newName,
			})
			updateResp := client.PUT("/api/vega-backend/v1/resources/"+resourceID, updatePayload)
			So(updateResp.StatusCode, ShouldEqual, http.StatusNoContent)

			verifyResp := client.GET("/api/vega-backend/v1/resources/" + resourceID)
			So(verifyResp.StatusCode, ShouldEqual, http.StatusOK)
			resource := extractFromEntriesResponse(verifyResp)
			So(resource["name"], ShouldEqual, newName)
		})

		Convey("DS302: 更新dataset资源schema", func() {
			resourceID, resourceData := createDataset()
			originalSchema, ok := resourceData["schema_definition"].([]any)
			So(ok, ShouldBeTrue)
			So(originalSchema, ShouldHaveLength, 1)

			newSchema := append(helpers.DeepCopySlice(originalSchema), map[string]any{
				"name": "address", "type": "text", "original_name": "address", "filterable": false,
			})
			updatePayload := helpers.BuildUpdatePayload(resourceData, map[string]any{
				"schema_definition": newSchema,
			})
			updateResp := client.PUT("/api/vega-backend/v1/resources/"+resourceID, updatePayload)
			So(updateResp.StatusCode, ShouldEqual, http.StatusNoContent)

			verifyResp := client.GET("/api/vega-backend/v1/resources/" + resourceID)
			So(verifyResp.StatusCode, ShouldEqual, http.StatusOK)
			savedSchema, ok := extractFromEntriesResponse(verifyResp)["schema_definition"].([]any)
			So(ok, ShouldBeTrue)
			So(savedSchema, ShouldHaveLength, 2)

			savedOriginal := savedSchema[0].(map[string]any)
			So(savedOriginal["name"], ShouldEqual, "id")
			savedAddress := savedSchema[1].(map[string]any)
			So(savedAddress["name"], ShouldEqual, "address")
			So(savedAddress["type"], ShouldEqual, "text")
			So(savedAddress["filterable"], ShouldEqual, false)
		})

		// 清理资源
		deleteTestResourceAndCatalog(client, t, resourceIDs, catalogID)
	})
}

// TestDatasetResourceDelete Dataset资源删除AT测试
// 测试编号前缀: DS4xx
func TestDatasetResourceDelete(t *testing.T) {
	Convey("Dataset资源删除AT测试 - 初始化", t, func() {
		var err error
		config, err := setup.LoadTestConfig()
		So(err, ShouldBeNil)

		client := testutil.NewHTTPClient(config.VegaBackend.BaseURL)
		err = client.CheckHealth()
		So(err, ShouldBeNil)

		// 创建测试用的catalog
		catalogID := createTestCatalog(client, config.TargetMariaDB)
		resourceIDs := []string{}

		// ========== 删除测试（DS401-DS410） ==========

		Convey("DS401: 删除存在的dataset资源", func() {
			// 创建
			payload := buildDatasetResourcePayload()
			payload["catalog_id"] = catalogID
			client.SetHeader("Content-Type", "application/json")
			createResp := client.POST("/api/vega-backend/v1/resources", payload)
			So(createResp.StatusCode, ShouldEqual, http.StatusCreated)
			resourceID := createResp.Body["id"].(string)
			resourceIDs = append(resourceIDs, resourceID)

			// 删除
			deleteResp := client.DELETE("/api/vega-backend/v1/resources/" + resourceID)
			So(deleteResp.StatusCode, ShouldEqual, http.StatusNoContent)

			// 验证已删除
			getResp := client.GET("/api/vega-backend/v1/resources/" + resourceID)
			So(getResp.StatusCode, ShouldEqual, http.StatusNotFound)
		})

		Convey("DS402: 删除不存在的resource", func() {
			resp := client.DELETE("/api/vega-backend/v1/resources/non-existent-id-12345")
			So(resp.StatusCode, ShouldEqual, http.StatusNotFound)
		})

		// 清理资源
		deleteTestResourceAndCatalog(client, t, resourceIDs, catalogID)
	})
}

// TestDatasetDocumentsCreate 测试批量创建dataset文档
func TestDatasetDocumentsCreate(t *testing.T) {
	Convey("DD101: 批量创建dataset文档", t, func() {
		var err error
		config, err := setup.LoadTestConfig()
		So(err, ShouldBeNil)

		client := testutil.NewHTTPClient(config.VegaBackend.BaseURL)
		err = client.CheckHealth()
		So(err, ShouldBeNil)

		// 创建测试用的catalog
		catalogID := createTestCatalog(client, config.TargetMariaDB)
		resourceIDs := []string{}

		// 创建测试用的dataset resource
		payload := buildDatasetResourcePayload()
		payload["catalog_id"] = catalogID
		createResp := client.POST("/api/vega-backend/v1/resources", payload)
		So(createResp.StatusCode, ShouldEqual, http.StatusCreated)
		resourceID := createResp.Body["id"].(string)
		resourceIDs = append(resourceIDs, resourceID)

		// 构建批量创建文档的payload
		documentsPayload := []map[string]any{
			{
				"recorded_at": time.Now().UnixMilli(),
				"name":        "User 1",
				"age":         25,
				"content":     "Test content",
			},
			{
				"recorded_at": time.Now().UnixMilli(),
				"name":        "User 2",
				"age":         35,
				"content":     "Test content",
			},
			{
				"recorded_at": time.Now().UnixMilli(),
				"name":        "User 3",
				"age":         40,
				"content":     "Test content",
			},
		}
		client.SetHeader("X-HTTP-Method-Override", "POST")
		resp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", documentsPayload)
		So(resp.StatusCode, ShouldEqual, http.StatusCreated)
		So(resp.Body["ids"], ShouldNotBeEmpty)
		ids, ok := resp.Body["ids"].([]interface{})
		So(ok, ShouldBeTrue)
		So(len(ids), ShouldEqual, 3)

		// 清理资源
		deleteTestResourceAndCatalog(client, t, resourceIDs, catalogID)
	})
}

// TestDatasetDocumentsList 测试列出dataset文档
func TestDatasetDocumentsList(t *testing.T) {
	Convey("DD102: 列出dataset文档", t, func() {
		var err error
		config, err := setup.LoadTestConfig()
		So(err, ShouldBeNil)

		client := testutil.NewHTTPClient(config.VegaBackend.BaseURL)
		err = client.CheckHealth()
		So(err, ShouldBeNil)

		// 创建测试用的catalog
		catalogID := createTestCatalog(client, config.TargetMariaDB)
		resourceIDs := []string{}

		// 创建测试用的dataset resource
		payload := buildDatasetResourcePayload()
		payload["catalog_id"] = catalogID
		createResp := client.POST("/api/vega-backend/v1/resources", payload)
		So(createResp.StatusCode, ShouldEqual, http.StatusCreated)
		resourceID := createResp.Body["id"].(string)
		resourceIDs = append(resourceIDs, resourceID)

		// 先创建一些文档
		documentsPayload := []map[string]any{
			{
				"recorded_at": time.Now().UnixMilli(),
				"id":          "doc1",
				"name":        "User 1",
				"age":         25,
				"email":       "user1@example.com",
				"active":      true,
				"tags":        []string{"tag1", "tag2"},
				"content":     "Test content",
			},
			{
				"recorded_at": time.Now().UnixMilli() + 1000,
				"id":          "doc2",
				"name":        "User 2",
				"age":         30,
				"email":       "user2@example.com",
				"active":      false,
				"tags":        []string{"tag2", "tag3"},
				"content":     "Test content",
			},
			{
				"recorded_at": time.Now().UnixMilli() + 2000,
				"id":          "doc3",
				"name":        "Admin User",
				"age":         35,
				"email":       "admin@example.com",
				"active":      true,
				"content":     "Test content",
			},
		}
		client.SetHeader("X-HTTP-Method-Override", "POST")
		createDocsResp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", documentsPayload)
		So(createDocsResp.StatusCode, ShouldEqual, http.StatusCreated)

		// 构建基础查询条件
		baseQuery := map[string]any{
			"start": time.Now().UnixMilli() - (24 * 3600 * 1000),
			"end":   time.Now().UnixMilli() + (24 * 3600 * 1000),
			"sort": []map[string]any{
				{
					"field":     "recorded_at",
					"direction": "asc",
				},
			},
			"offset":           0,
			"limit":            10,
			"need_total":       true,
			"use_search_after": false,
		}

		// 测试函数
		testFilterQuery := func(filterCondition map[string]any, expectedMinResults int) {
			query := make(map[string]any)
			for k, v := range baseQuery {
				query[k] = v
			}
			query["filter_condition"] = filterCondition

			// 使用POST请求到/data端点（method override GET）
			client.SetHeader("X-HTTP-Method-Override", "GET")
			resp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", query)
			client.RemoveHeader("X-HTTP-Method-Override")
			So(resp.StatusCode, ShouldEqual, http.StatusOK)

			if resp.Body != nil && resp.Body["entries"] != nil {
				entries := resp.Body["entries"].([]any)
				So(len(entries), ShouldBeGreaterThanOrEqualTo, expectedMinResults)
			}
		}

		// 测试等于查询
		Convey("DD102.1: 等于查询 (eq)", func() {
			testFilterQuery(map[string]any{
				"operation":  "eq",
				"field":      "name",
				"value":      "User 1",
				"value_from": "const",
			}, 1)
		})

		// 测试不等于查询
		Convey("DD102.2: 不等于查询 (not_eq)", func() {
			testFilterQuery(map[string]any{
				"operation":  "!=",
				"field":      "name",
				"value":      "User 1",
				"value_from": "const",
			}, 2)
		})

		// 测试大于查询
		Convey("DD102.3: 大于查询 (gt)", func() {
			testFilterQuery(map[string]any{
				"operation":  "gt",
				"field":      "age",
				"value":      25,
				"value_from": "const",
			}, 2)
		})

		// 测试大于等于查询
		Convey("DD102.4: 大于等于查询 (gte)", func() {
			testFilterQuery(map[string]any{
				"operation":  "gte",
				"field":      "age",
				"value":      30,
				"value_from": "const",
			}, 2)
		})

		// 测试小于查询
		Convey("DD102.5: 小于查询 (lt)", func() {
			testFilterQuery(map[string]any{
				"operation":  "lt",
				"field":      "age",
				"value":      30,
				"value_from": "const",
			}, 1)
		})

		// 测试小于等于查询
		Convey("DD102.6: 小于等于查询 (lte)", func() {
			testFilterQuery(map[string]any{
				"operation":  "lte",
				"field":      "age",
				"value":      30,
				"value_from": "const",
			}, 2)
		})

		// 测试在集合中查询
		Convey("DD102.7: 在集合中查询 (in)", func() {
			testFilterQuery(map[string]any{
				"operation":  "in",
				"field":      "id",
				"value":      []string{"doc1", "doc2"},
				"value_from": "const",
			}, 2)
		})

		// 测试不在集合中查询
		Convey("DD102.8: 不在集合中查询 (not_in)", func() {
			testFilterQuery(map[string]any{
				"operation":  "not_in",
				"field":      "id",
				"value":      []string{"doc1"},
				"value_from": "const",
			}, 2)
		})

		// 测试模糊匹配查询
		Convey("DD102.9: 模糊匹配查询 (like)", func() {
			testFilterQuery(map[string]any{
				"operation":  "like",
				"field":      "name",
				"value":      "User%",
				"value_from": "const",
			}, 2)
		})

		// 测试模糊不匹配查询
		Convey("DD102.10: 不模糊匹配查询 (not_like)", func() {
			testFilterQuery(map[string]any{
				"operation":  "not_like",
				"field":      "name",
				"value":      "%User",
				"value_from": "const",
			}, 2)
		})

		// 测试包含查询
		Convey("DD102.11: 包含查询 (contain)", func() {
			testFilterQuery(map[string]any{
				"operation":  "contain",
				"field":      "tags",
				"value":      []any{"tag2"},
				"value_from": "const",
			}, 2)
		})

		// 测试不包含查询
		Convey("DD102.12: 不包含查询 (not_contain)", func() {
			testFilterQuery(map[string]any{
				"operation":  "not_contain",
				"field":      "tags",
				"value":      []any{"tag3"},
				"value_from": "const",
			}, 2)
		})

		// 测试前缀匹配查询
		Convey("DD102.13: 前缀匹配查询 (prefix)", func() {
			testFilterQuery(map[string]any{
				"operation":  "prefix",
				"field":      "email",
				"value":      "user",
				"value_from": "const",
			}, 2)
		})

		// 测试不前缀匹配查询
		Convey("DD102.14: 不前缀匹配查询 (not_prefix)", func() {
			testFilterQuery(map[string]any{
				"operation":  "not_prefix",
				"field":      "email",
				"value":      "user",
				"value_from": "const",
			}, 1)
		})

		// 测试字段存在查询
		Convey("DD102.15: 字段存在查询 (exist)", func() {
			testFilterQuery(map[string]any{
				"operation":  "exist",
				"field":      "tags",
				"value_from": "const",
			}, 2)
		})

		// 测试字段不存在查询
		Convey("DD102.16: 字段不存在查询 (not_exist)", func() {
			testFilterQuery(map[string]any{
				"operation":  "not_exist",
				"field":      "tags",
				"value_from": "const",
			}, 1)
		})

		// 测试字段为null查询
		Convey("DD102.17: 字段为null查询 (null)", func() {
			testFilterQuery(map[string]any{
				"operation":  "null",
				"field":      "tags",
				"value_from": "const",
			}, 1)
		})

		// 测试字段不为null查询
		Convey("DD102.18: 字段不为null查询 (not_null)", func() {
			testFilterQuery(map[string]any{
				"operation":  "not_null",
				"field":      "tags",
				"value_from": "const",
			}, 2)
		})

		// 测试布尔值true查询
		Convey("DD102.19: 布尔值true查询 (true)", func() {
			testFilterQuery(map[string]any{
				"operation":  "true",
				"field":      "active",
				"value_from": "const",
			}, 2)
		})

		// 测试布尔值false查询
		Convey("DD102.20: 布尔值false查询 (false)", func() {
			testFilterQuery(map[string]any{
				"operation":  "false",
				"field":      "active",
				"value_from": "const",
			}, 1)
		})

		// 测试范围查询
		Convey("DD102.21: 范围查询 (range)", func() {
			testFilterQuery(map[string]any{
				"operation":  "range",
				"field":      "age",
				"value":      []int{25, 35},
				"value_from": "const",
			}, 2)
		})

		// 测试between查询
		Convey("DD102.22: between查询 (between)", func() {
			testFilterQuery(map[string]any{
				"operation":  "between",
				"field":      "age",
				"value":      []int{25, 35},
				"value_from": "const",
			}, 3)
		})

		// 测试逻辑AND查询
		Convey("DD102.23: 逻辑AND查询 (and)", func() {
			testFilterQuery(map[string]any{
				"operation": "and",
				"sub_conditions": []map[string]any{
					{
						"operation":  "eq",
						"field":      "active",
						"value":      true,
						"value_from": "const",
					},
					{
						"operation":  "gt",
						"field":      "age",
						"value":      30,
						"value_from": "const",
					},
				},
			}, 1)
		})

		// 测试逻辑OR查询
		Convey("DD102.24: 逻辑OR查询 (or)", func() {
			testFilterQuery(map[string]any{
				"operation": "or",
				"sub_conditions": []map[string]any{
					{
						"operation":  "eq",
						"field":      "name",
						"value":      "User 1",
						"value_from": "const",
					},
					{
						"operation":  "eq",
						"field":      "name",
						"value":      "User 2",
						"value_from": "const",
					},
				},
			}, 2)
		})

		// 测试match查询
		Convey("DD102.25: match查询 (match field)", func() {
			testFilterQuery(map[string]any{
				"operation":  "match",
				"field":      "name",
				"value":      "User",
				"value_from": "const",
			}, 2)
		})

		// 测试match查询
		Convey("DD102.25.2: match查询 (match fields)", func() {
			testFilterQuery(map[string]any{
				"operation":  "match",
				"fields":     []string{"name"},
				"value":      "User",
				"value_from": "const",
			}, 2)
		})

		// 测试match_phrase查询
		Convey("DD102.26: match_phrase查询 (match_phrase field)", func() {
			testFilterQuery(map[string]any{
				"operation":  "match_phrase",
				"field":      "name",
				"value":      "Admin User",
				"value_from": "const",
			}, 1)
		})

		// 测试match_phrase查询
		Convey("DD102.26.2: match_phrase查询 (match_phrase fields)", func() {
			testFilterQuery(map[string]any{
				"operation":  "match_phrase",
				"fields":     []string{"name"},
				"value":      "Admin User",
				"value_from": "const",
			}, 1)
		})

		// 测试multi_match查询
		Convey("DD102.27: multi_match查询 (multi_match)", func() {
			testFilterQuery(map[string]any{
				"operation":  "multi_match",
				"match_type": "best_fields",
				"fields":     []string{"name", "email"},
				"value":      "User",
				"value_from": "const",
			}, 2)
		})

		// 测试regex查询
		Convey("DD102.28: regex查询 (regex)", func() {
			testFilterQuery(map[string]any{
				"operation":  "regex",
				"field":      "email",
				"value":      ".*@example\\.com",
				"value_from": "const",
			}, 3)
		})

		// 测试empty查询
		Convey("DD102.29: empty查询 (empty)", func() {
			testFilterQuery(map[string]any{
				"operation":  "empty",
				"field":      "tags",
				"value_from": "const",
			}, 1)
		})

		// 测试not_empty查询
		Convey("DD102.30: not_empty查询 (not_empty)", func() {
			testFilterQuery(map[string]any{
				"operation":  "not_empty",
				"field":      "tags",
				"value_from": "const",
			}, 2)
		})

		// 测试out_range查询
		Convey("DD102.31: out_range查询 (out_range)", func() {
			testFilterQuery(map[string]any{
				"operation":  "out_range",
				"field":      "age",
				"value":      []int{30, 35},
				"value_from": "const",
			}, 1)
		})

		// 测试AND里面嵌套OR查询
		Convey("DD102.33: AND里面嵌套OR查询 (and with nested or)", func() {
			testFilterQuery(map[string]any{
				"operation": "and",
				"sub_conditions": []map[string]any{
					{
						"operation":  "eq",
						"field":      "active",
						"value":      true,
						"value_from": "const",
					},
					{
						"operation": "or",
						"sub_conditions": []map[string]any{
							{
								"operation":  "eq",
								"field":      "name",
								"value":      "User 1",
								"value_from": "const",
							},
							{
								"operation":  "eq",
								"field":      "name",
								"value":      "Admin User",
								"value_from": "const",
							},
						},
					},
				},
			}, 2)
		})

		// 测试in查询text字段
		Convey("DD102.34: in查询text字段 (in text field)", func() {
			testFilterQuery(map[string]any{
				"operation":  "in",
				"field":      "name",
				"value":      []string{"User 1", "Admin User"},
				"value_from": "const",
			}, 2)
		})

		// 测试not_in查询text字段
		Convey("DD102.35: not_in查询text字段 (not_in text field)", func() {
			testFilterQuery(map[string]any{
				"operation":  "not_in",
				"field":      "name",
				"value":      []string{"User 2"},
				"value_from": "const",
			}, 2)
		})

		// 清理资源
		deleteTestResourceAndCatalog(client, t, resourceIDs, catalogID)
	})
}

// TestDatasetDocumentsVectorQuery 验证真实向量字段的查询和向量条件内的过滤。
func TestDatasetDocumentsVectorQuery(t *testing.T) {
	modelID := strings.TrimSpace(os.Getenv(embeddingModelEnv))
	if modelID == "" {
		t.Fatalf("请通过 %s 指定验收环境中已登记的 embedding 模型 ID", embeddingModelEnv)
	}

	Convey("DD102.32: Dataset 向量查询", t, func() {
		config, err := setup.LoadTestConfig()
		So(err, ShouldBeNil)
		client := testutil.NewHTTPClient(config.VegaBackend.BaseURL)
		So(client.CheckHealth(), ShouldBeNil)

		catalogID := createTestCatalog(client, config.TargetMariaDB)
		var resourceIDs []string
		Reset(func() { deleteTestResourceAndCatalog(client, t, resourceIDs, catalogID) })

		payload := map[string]any{
			"catalog_id": catalogID,
			"name":       generateUniqueName("test-dataset-vector-query"),
			"category":   "dataset",
			"schema_definition": []map[string]any{
				{"name": "active", "type": "boolean"},
				datasetVectorField("embedding", modelID),
			},
		}
		created := client.POST("/api/vega-backend/v1/resources", payload)
		So(created.StatusCode, ShouldEqual, http.StatusCreated)
		resourceID := created.Body["id"].(string)
		resourceIDs = append(resourceIDs, resourceID)
		dimension := datasetVectorDimension(client, resourceID, "embedding")
		So(dimension, ShouldBeGreaterThan, 0)

		dataURL := "/api/vega-backend/v1/resources/" + resourceID + "/data"
		client.SetHeader("X-HTTP-Method-Override", "POST")
		documents := client.POST(dataURL, []map[string]any{
			{"active": true, "embedding": generateVector(dimension)},
			{"active": false, "embedding": generateVector(dimension)},
			{"active": true, "embedding": generateVector(dimension)},
		})
		client.RemoveHeader("X-HTTP-Method-Override")
		So(documents.StatusCode, ShouldEqual, http.StatusCreated)
		So(documents.Body["ids"], ShouldHaveLength, 3)

		queryVector := func(subConditions []map[string]any) []any {
			client.SetHeader("X-HTTP-Method-Override", "GET")
			defer client.RemoveHeader("X-HTTP-Method-Override")
			resp := client.POST(dataURL, map[string]any{
				"paging": map[string]any{"mode": "single", "limit": 10},
				"filter_condition": map[string]any{
					"operation":      "knn_vector",
					"field":          "embedding",
					"value":          generateVector(dimension),
					"value_from":     "const",
					"k":              3,
					"sub_conditions": subConditions,
				},
			})
			So(resp.StatusCode, ShouldEqual, http.StatusOK)
			entries, ok := resp.Body["entries"].([]any)
			So(ok, ShouldBeTrue)
			return entries
		}

		Convey("返回最近向量", func() {
			So(queryVector(nil), ShouldNotBeEmpty)
		})
		Convey("DD102.32.1: 在向量查询中应用过滤条件", func() {
			entries := queryVector([]map[string]any{
				{"operation": "false", "field": "active", "value_from": "const"},
			})
			So(entries, ShouldHaveLength, 1)
			So(entries[0].(map[string]any)["active"], ShouldBeFalse)
		})
	})
}

// TestDatasetDocumentGet 测试获取dataset文档
func TestDatasetDocumentGet(t *testing.T) {
	Convey("DD103: 获取dataset文档", t, func() {
		var err error
		config, err := setup.LoadTestConfig()
		So(err, ShouldBeNil)

		client := testutil.NewHTTPClient(config.VegaBackend.BaseURL)
		err = client.CheckHealth()
		So(err, ShouldBeNil)

		// 创建测试用的catalog
		catalogID := createTestCatalog(client, config.TargetMariaDB)
		resourceIDs := []string{}

		// 创建测试用的dataset resource
		payload := buildDatasetResourcePayload()
		payload["catalog_id"] = catalogID
		createResp := client.POST("/api/vega-backend/v1/resources", payload)
		So(createResp.StatusCode, ShouldEqual, http.StatusCreated)
		resourceID := createResp.Body["id"].(string)
		resourceIDs = append(resourceIDs, resourceID)

		// 先创建一个文档（使用批量创建接口）
		docPayload := buildDatasetDocumentPayload()
		client.SetHeader("X-HTTP-Method-Override", "POST")
		createDocResp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", []map[string]any{docPayload})
		So(createDocResp.StatusCode, ShouldEqual, http.StatusCreated)
		So(createDocResp.Body["ids"], ShouldNotBeEmpty)
		ids, ok := createDocResp.Body["ids"].([]interface{})
		So(ok, ShouldBeTrue)
		So(len(ids), ShouldBeGreaterThan, 0)

		// 获取文档（使用POST /:id/data端点，method override GET）
		queryPayload := map[string]any{
			"start":      time.Now().UnixMilli() - (24 * 3600 * 1000),
			"end":        time.Now().UnixMilli(),
			"offset":     0,
			"limit":      10,
			"need_total": true,
		}
		client.SetHeader("X-HTTP-Method-Override", "GET")
		resp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", queryPayload)
		client.RemoveHeader("X-HTTP-Method-Override")
		So(resp.StatusCode, ShouldEqual, http.StatusOK)
		So(resp.Body["entries"], ShouldNotBeEmpty)

		// 清理资源
		deleteTestResourceAndCatalog(client, t, resourceIDs, catalogID)
	})
}

// TestDatasetDocumentUpdate 测试更新dataset文档
func TestDatasetDocumentUpdate(t *testing.T) {
	Convey("DD104: 更新dataset文档", t, func() {
		var err error
		config, err := setup.LoadTestConfig()
		So(err, ShouldBeNil)

		client := testutil.NewHTTPClient(config.VegaBackend.BaseURL)
		err = client.CheckHealth()
		So(err, ShouldBeNil)

		// 创建测试用的catalog
		catalogID := createTestCatalog(client, config.TargetMariaDB)
		resourceIDs := []string{}

		// 创建测试用的dataset resource
		payload := buildDatasetResourcePayload()
		payload["catalog_id"] = catalogID
		createResp := client.POST("/api/vega-backend/v1/resources", payload)
		So(createResp.StatusCode, ShouldEqual, http.StatusCreated)
		resourceID := createResp.Body["id"].(string)
		resourceIDs = append(resourceIDs, resourceID)

		// 先创建一个文档（使用批量创建接口）
		docPayload := buildDatasetDocumentPayload()
		client.SetHeader("X-HTTP-Method-Override", "POST")
		createDocResp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", []map[string]any{docPayload})
		client.RemoveHeader("X-HTTP-Method-Override")
		So(createDocResp.StatusCode, ShouldEqual, http.StatusCreated)
		So(createDocResp.Body["ids"], ShouldNotBeEmpty)
		ids, ok := createDocResp.Body["ids"].([]interface{})
		So(ok, ShouldBeTrue)
		So(len(ids), ShouldBeGreaterThan, 0)
		docID := ids[0].(string)

		// 更新文档（使用批量更新接口）
		updatePayload := []map[string]any{
			{
				"id": docID,
				"document": map[string]any{
					"name":    "Updated Test User",
					"content": "Updated Test Document",
				},
			},
		}

		client.SetHeader("X-HTTP-Method-Override", "PUT")
		resp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", updatePayload)
		client.RemoveHeader("X-HTTP-Method-Override")
		So(resp.StatusCode, ShouldEqual, http.StatusNoContent)

		// 清理资源
		deleteTestResourceAndCatalog(client, t, resourceIDs, catalogID)
	})
}

// TestDatasetDocumentDelete 测试删除dataset文档
func TestDatasetDocumentDelete(t *testing.T) {
	Convey("DD105: 删除dataset文档", t, func() {
		var err error
		config, err := setup.LoadTestConfig()
		So(err, ShouldBeNil)

		client := testutil.NewHTTPClient(config.VegaBackend.BaseURL)
		err = client.CheckHealth()
		So(err, ShouldBeNil)

		// 创建测试用的catalog
		catalogID := createTestCatalog(client, config.TargetMariaDB)
		resourceIDs := []string{}

		// 创建测试用的dataset resource
		payload := buildDatasetResourcePayload()
		payload["catalog_id"] = catalogID
		createResp := client.POST("/api/vega-backend/v1/resources", payload)
		So(createResp.StatusCode, ShouldEqual, http.StatusCreated)
		resourceID := createResp.Body["id"].(string)
		resourceIDs = append(resourceIDs, resourceID)

		// 先创建一个文档（使用批量创建接口）
		docPayload := buildDatasetDocumentPayload()
		client.SetHeader("X-HTTP-Method-Override", "POST")
		createDocResp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", []map[string]any{docPayload})
		client.RemoveHeader("X-HTTP-Method-Override")
		So(createDocResp.StatusCode, ShouldEqual, http.StatusCreated)
		So(createDocResp.Body["ids"], ShouldNotBeEmpty)
		ids, ok := createDocResp.Body["ids"].([]interface{})
		So(ok, ShouldBeTrue)
		So(len(ids), ShouldBeGreaterThan, 0)
		docID := ids[0].(string)

		// 删除文档（使用 DELETE /resources/{id}/data/{doc_ids} 接口）
		resp := client.DELETE("/api/vega-backend/v1/resources/" + resourceID + "/data/" + docID)
		So(resp.StatusCode, ShouldEqual, http.StatusNoContent)

		// 清理资源
		deleteTestResourceAndCatalog(client, t, resourceIDs, catalogID)
	})
}

// TestDatasetDocumentDeleteByQuery 测试通过查询条件删除dataset文档
func TestDatasetDocumentDeleteByQuery(t *testing.T) {
	Convey("DD106: 通过查询条件删除dataset文档", t, func() {
		var err error
		config, err := setup.LoadTestConfig()
		So(err, ShouldBeNil)

		client := testutil.NewHTTPClient(config.VegaBackend.BaseURL)
		err = client.CheckHealth()
		So(err, ShouldBeNil)

		// 创建测试用的catalog
		catalogID := createTestCatalog(client, config.TargetMariaDB)
		resourceIDs := []string{}

		// 创建测试用的dataset resource
		payload := buildDatasetResourcePayload()
		payload["catalog_id"] = catalogID
		createResp := client.POST("/api/vega-backend/v1/resources", payload)
		So(createResp.StatusCode, ShouldEqual, http.StatusCreated)
		resourceID := createResp.Body["id"].(string)
		resourceIDs = append(resourceIDs, resourceID)

		// 先创建多个文档（使用批量创建接口）
		documentsPayload := []map[string]any{
			{
				"recorded_at": time.Now().UnixMilli(),
				"name":        "User 1",
				"age":         25,
				"content":     "Test content",
			},
			{
				"recorded_at": time.Now().UnixMilli(),
				"name":        "User 2",
				"age":         35,
				"content":     "Test content",
			},
			{
				"recorded_at": time.Now().UnixMilli(),
				"name":        "User 3",
				"age":         40,
				"content":     "Test content",
			},
		}
		client.SetHeader("X-HTTP-Method-Override", "POST")
		createDocResp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", documentsPayload)
		client.RemoveHeader("X-HTTP-Method-Override")
		So(createDocResp.StatusCode, ShouldEqual, http.StatusCreated)
		So(createDocResp.Body["ids"], ShouldNotBeEmpty)

		// 构建查询条件（例如删除age大于30的文档）
		// 直接使用OpenSearch查询DSL格式
		queryPayload := map[string]any{
			"filter_condition": map[string]any{
				"operation":  "range",
				"field":      "age",
				"value":      []int{25, 35},
				"value_from": "const",
			},
		}

		// 通过查询条件删除文档（使用POST请求，method override DELETE）
		client.SetHeader("X-HTTP-Method-Override", "DELETE")
		resp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", queryPayload)
		client.RemoveHeader("X-HTTP-Method-Override")
		So(resp.StatusCode, ShouldEqual, http.StatusNoContent)

		// 验证是否删除了符合条件的文档
		// 使用POST请求，method override GET
		client.SetHeader("X-HTTP-Method-Override", "GET")
		getResp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", map[string]any{
			"offset":     0,
			"limit":      10,
			"need_total": false,
		})
		client.RemoveHeader("X-HTTP-Method-Override")
		So(getResp.StatusCode, ShouldEqual, http.StatusOK)
		if getResp.Body != nil && getResp.Body["entries"] != nil {
			entries := getResp.Body["entries"].([]any)
			So(len(entries), ShouldEqual, 1) // 只有User 1符合条件（age=25）
		}

		// 清理资源
		deleteTestResourceAndCatalog(client, t, resourceIDs, catalogID)
	})
}

// TestDatasetDocumentsSearchAfter 测试使用search after进行分页查询
func TestDatasetDocumentsSearchAfter(t *testing.T) {
	Convey("DD107: 使用search after进行分页查询", t, func() {
		var err error
		config, err := setup.LoadTestConfig()
		So(err, ShouldBeNil)

		client := testutil.NewHTTPClient(config.VegaBackend.BaseURL)
		err = client.CheckHealth()
		So(err, ShouldBeNil)

		// 创建测试用的catalog
		catalogID := createTestCatalog(client, config.TargetMariaDB)
		resourceIDs := []string{}

		// 创建测试用的dataset resource
		payload := buildDatasetResourcePayload()
		payload["catalog_id"] = catalogID
		createResp := client.POST("/api/vega-backend/v1/resources", payload)
		So(createResp.StatusCode, ShouldEqual, http.StatusCreated)
		resourceID := createResp.Body["id"].(string)
		resourceIDs = append(resourceIDs, resourceID)

		// 先创建多个文档（使用批量创建接口）
		documentsPayload := []map[string]any{}
		for i := 1; i <= 5; i++ {
			documentsPayload = append(documentsPayload, map[string]any{
				"recorded_at": time.Now().UnixMilli() + int64(i),
				"name":        fmt.Sprintf("User %d", i),
				"age":         20 + i,
				"content":     "Test content",
			})
		}
		client.SetHeader("X-HTTP-Method-Override", "POST")
		createDocResp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", documentsPayload)
		client.RemoveHeader("X-HTTP-Method-Override")
		So(createDocResp.StatusCode, ShouldEqual, http.StatusCreated)
		So(createDocResp.Body["ids"], ShouldNotBeEmpty)

		// 第一次查询，使用sort和limit=2
		client.SetHeader("X-HTTP-Method-Override", "GET")
		firstResp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", map[string]any{
			"limit": 2,
			"sort": []map[string]any{
				{
					"field":     "age",
					"direction": "asc",
				},
			},
			"need_total": true,
		})
		client.RemoveHeader("X-HTTP-Method-Override")
		So(firstResp.StatusCode, ShouldEqual, http.StatusOK)
		So(firstResp.Body["entries"], ShouldNotBeEmpty)
		entries := firstResp.Body["entries"].([]any)
		So(len(entries), ShouldEqual, 2)

		// 提取最后一个文档的sort值作为search_after参数
		var searchAfter []any
		if len(entries) > 0 {
			lastEntry := entries[len(entries)-1].(map[string]any)
			// 假设age是排序字段，使用age值作为search_after
			if age, ok := lastEntry["age"].(float64); ok {
				searchAfter = []any{age}
			}
		}

		// 第二次查询，使用search_after进行分页
		client.SetHeader("X-HTTP-Method-Override", "GET")
		secondResp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", map[string]any{
			"limit": 2,
			"sort": []map[string]any{
				{
					"field":     "age",
					"direction": "asc",
				},
			},
			"search_after": searchAfter,
			"need_total":   true,
		})
		client.RemoveHeader("X-HTTP-Method-Override")
		So(secondResp.StatusCode, ShouldEqual, http.StatusOK)
		So(secondResp.Body["entries"], ShouldNotBeEmpty)
		secondEntries := secondResp.Body["entries"].([]any)
		So(len(secondEntries), ShouldEqual, 2)

		// 清理资源
		deleteTestResourceAndCatalog(client, t, resourceIDs, catalogID)
	})
}

// TestDatasetDocumentsSourceFilter 测试指定_source搜索
func TestDatasetDocumentsSourceFilter(t *testing.T) {
	Convey("DD108: 指定_source搜索", t, func() {
		var err error
		config, err := setup.LoadTestConfig()
		So(err, ShouldBeNil)

		client := testutil.NewHTTPClient(config.VegaBackend.BaseURL)
		err = client.CheckHealth()
		So(err, ShouldBeNil)

		// 创建测试用的catalog
		catalogID := createTestCatalog(client, config.TargetMariaDB)
		resourceIDs := []string{}

		// 创建测试用的dataset resource
		payload := buildDatasetResourcePayload()
		payload["catalog_id"] = catalogID
		createResp := client.POST("/api/vega-backend/v1/resources", payload)
		So(createResp.StatusCode, ShouldEqual, http.StatusCreated)
		resourceID := createResp.Body["id"].(string)
		resourceIDs = append(resourceIDs, resourceID)

		// 先创建文档（使用批量创建接口）
		documentsPayload := []map[string]any{
			{
				"recorded_at": time.Now().UnixMilli(),
				"name":        "Test User",
				"age":         30,
				"content":     "Test content",
			},
		}
		client.SetHeader("X-HTTP-Method-Override", "POST")
		createDocResp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", documentsPayload)
		client.RemoveHeader("X-HTTP-Method-Override")
		So(createDocResp.StatusCode, ShouldEqual, http.StatusCreated)
		So(createDocResp.Body["ids"], ShouldNotBeEmpty)

		// 测试指定输出字段（只返回name和age字段）
		client.SetHeader("X-HTTP-Method-Override", "GET")
		resp := client.POST("/api/vega-backend/v1/resources/"+resourceID+"/data", map[string]any{
			"offset":        0,
			"limit":         10,
			"output_fields": []string{"name", "age", "_score"},
			"need_total":    false,
		})
		client.RemoveHeader("X-HTTP-Method-Override")
		So(resp.StatusCode, ShouldEqual, http.StatusOK)
		So(resp.Body["entries"], ShouldNotBeEmpty)

		// 验证返回的文档只包含指定的字段
		entries := resp.Body["entries"].([]any)
		So(len(entries), ShouldEqual, 1)

		doc := entries[0].(map[string]any)
		// 检查是否包含name和age字段
		So(doc["name"], ShouldNotBeEmpty)
		So(doc["age"], ShouldNotBeEmpty)
		So(doc["_score"], ShouldNotBeEmpty)
		// 检查是否不包含content字段
		_, hasContent := doc["content"]
		So(hasContent, ShouldBeFalse)

		// 清理资源
		deleteTestResourceAndCatalog(client, t, resourceIDs, catalogID)
	})
}
