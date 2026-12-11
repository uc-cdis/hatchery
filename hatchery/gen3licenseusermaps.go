package hatchery

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/expression"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/google/uuid"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type Gen3LicenseUserMap struct {
	ItemId             string `json:"itemId"`
	Environment        string `json:"environment"`
	LicenseType        string `json:"licenseType"`
	IsActive           string `json:"isActive"`
	UserId             string `json:"userId"`
	LicenseId          int    `json:"licenseId"`
	FirstUsedTimestamp int    `json:"firstUsedTimestamp"`
	LastUsedTimestamp  int    `json:"lastUsedTimestamp"`
}

var initializeDbConfig = func() *DbConfig {
	ctx := context.TODO()
	// Create a new dynamoDB client
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	// Use this endpoint for running locally
	// Endpoint: aws.String("http://localhost:8000"),
	if err != nil {
		Config.Logger.Printf("Error loading AWS config: %s", err)
		return nil
	}

	payModelTableConfig := getPayModelTableCreds(cfg)
	return &DbConfig{
		DynamoDb: dynamodb.NewFromConfig(payModelTableConfig),
	}
}

var validateContainerLicenseInfo = func(containerName string, licenseInfo LicenseInfo) error {

	var ok = true
	// print any items that are missing from LicenseInfo
	if !licenseInfo.Enabled {
		Config.Logger.Printf("Warning: License is not enabled for container %s\n", containerName)
		ok = false
	}
	if licenseInfo.LicenseType == "" {
		Config.Logger.Printf("Error in container config. Empty LicenseType for container %s\n", containerName)
		ok = false
	}
	if licenseInfo.MaxLicenseIds == 0 {
		Config.Logger.Printf("Error in container config. Empty or 0 MaxLicenseIds for container %s\n", containerName)
		ok = false
	}
	if licenseInfo.G3autoName == "" {
		Config.Logger.Printf("Error in container config. Empty G3autoName for container %s\n", containerName)
		ok = false
	}
	if licenseInfo.G3autoKey == "" {
		Config.Logger.Printf("Error in container config. Empty G3autoKey for container %s\n", containerName)
		ok = false
	}
	if licenseInfo.FilePath == "" {
		Config.Logger.Printf("Error in container config. Empty FilePath for container %s\n", containerName)
		ok = false
	}
	if licenseInfo.WorkspaceFlavor == "" {
		Config.Logger.Printf("Error in container config. Empty WorkspaceFlavor for container %s\n", containerName)
		ok = false
	}
	if ok {
		return nil
	} else {
		return errors.New("container LicenseInfo is misconfigured")
	}
}

func getItemsFromQuery(dbconfig *DbConfig, queryInput *dynamodb.QueryInput) ([]map[string]types.AttributeValue, error) {
	ctx := context.TODO()
	// Get items from a db query
	queryOutput, err := dbconfig.DynamoDb.Query(ctx, queryInput)
	if err != nil {
		return nil, err
	}
	tableItems := queryOutput.Items
	// If the query result is paginated then get the rest of the items
	for len(queryOutput.LastEvaluatedKey) > 0 {
		queryInput.ExclusiveStartKey = queryOutput.LastEvaluatedKey
		queryOutput, err = dbconfig.DynamoDb.Query(ctx, queryInput)
		if err != nil {
			return nil, err
		}
		tableItems = append(tableItems, queryOutput.Items...)
	}
	return tableItems, nil
}

var getActiveGen3LicenseUserMaps = func(dbconfig *DbConfig, container Container) (gen3LicenseUserMaps []Gen3LicenseUserMap, err error) {
	// Query the table to get all active gen3 license user map items
	emptyList := []Gen3LicenseUserMap{}

	targetEnvironment := os.Getenv("GEN3_ENDPOINT")
	err = validateContainerLicenseInfo(container.Name, container.License)
	if err != nil {
		Config.Logger.Printf("Gen3License table info for container is not configured or is misconfigured.")
		return emptyList, nil
	}
	if Config.Config.LicenseUserMapsTable == "" || Config.Config.LicenseUserMapsGSI == "" {
		Config.Logger.Printf("Gen3License table info is not configured.")
		return emptyList, nil
	}

	// Query on global secondary index and filter by license type (eg. "STATA")
	keyEx1 := expression.Key("environment").Equal(expression.Value(targetEnvironment))
	keyEx2 := expression.Key("isActive").Equal(expression.Value("True"))
	filt := expression.Name("licenseType").Equal(expression.Value(container.License.LicenseType))
	expr, err := expression.NewBuilder().WithKeyCondition(expression.KeyAnd(keyEx1, keyEx2)).WithFilter(filt).Build()
	if err != nil {
		Config.Logger.Printf("Error in building expression for query: %s", err)
		return emptyList, err
	}
	queryUserMapsInput := &dynamodb.QueryInput{
		TableName:                 aws.String(Config.Config.LicenseUserMapsTable),
		IndexName:                 aws.String(Config.Config.LicenseUserMapsGSI),
		ExpressionAttributeNames:  expr.Names(),
		ExpressionAttributeValues: expr.Values(),
		KeyConditionExpression:    expr.KeyCondition(),
		FilterExpression:          expr.Filter(),
	}
	licenseUserMapItems, err := getItemsFromQuery(dbconfig, queryUserMapsInput)
	if err != nil {
		Config.Logger.Printf("Error in active user query: %s", err)
		return emptyList, err
	}

	// Populate list of all active gen3 license user maps
	var gen3LicenseUsers []Gen3LicenseUserMap
	err = attributevalue.UnmarshalListOfMapsWithOptions(licenseUserMapItems, &gen3LicenseUsers, decodeUsingJSONTags)
	if err != nil {
		Config.Logger.Printf("Error in unmarshalling active gen3 license user maps: %s", err)
		return emptyList, err
	}
	Config.Logger.Printf("Debug: active gen3 license user maps %v", gen3LicenseUsers)
	return gen3LicenseUsers, nil
}

var getLicenseUserMapsForUser = func(dbconfig *DbConfig, userId string) (gen3LicenseUserMaps []Gen3LicenseUserMap, err error) {
	// Query the table to get all gen3 license user map items for user
	emptyList := []Gen3LicenseUserMap{}

	targetEnvironment := os.Getenv("GEN3_ENDPOINT")
	if Config.Config.LicenseUserMapsTable == "" || Config.Config.LicenseUserMapsGSI == "" {
		Config.Logger.Printf("Gen3License table info is not configured.")
		return emptyList, nil
	}

	// Query on global secondary index and filter by userId
	keyEx1 := expression.Key("environment").Equal(expression.Value(targetEnvironment))
	keyEx2 := expression.Key("isActive").Equal(expression.Value("True"))
	filt := expression.Name("userId").Equal(expression.Value(userId))
	expr, err := expression.NewBuilder().WithKeyCondition(expression.KeyAnd(keyEx1, keyEx2)).WithFilter(filt).Build()
	if err != nil {
		Config.Logger.Printf("Error in building expression for query: %s", err)
		return emptyList, err
	}
	queryUserMapsInput := &dynamodb.QueryInput{
		TableName:                 aws.String(Config.Config.LicenseUserMapsTable),
		IndexName:                 aws.String(Config.Config.LicenseUserMapsGSI),
		ExpressionAttributeNames:  expr.Names(),
		ExpressionAttributeValues: expr.Values(),
		KeyConditionExpression:    expr.KeyCondition(),
		FilterExpression:          expr.Filter(),
	}
	licenseUserMapItems, err := getItemsFromQuery(dbconfig, queryUserMapsInput)
	if err != nil {
		Config.Logger.Printf("Error in items for user query: %s", err)
		return emptyList, err
	}

	// Populate list of gen3 license user maps for user
	var gen3LicenseUsers []Gen3LicenseUserMap
	err = attributevalue.UnmarshalListOfMapsWithOptions(licenseUserMapItems, &gen3LicenseUsers, decodeUsingJSONTags)
	if err != nil {
		Config.Logger.Printf("Error in unmarshalling gen3 license user maps for user: %s", err)
		return emptyList, err
	}
	Config.Logger.Printf("Debug: gen3 license user maps for user %v", gen3LicenseUsers)
	return gen3LicenseUsers, nil
}

func getNextLicenseId(activeGen3LicenseUserMaps []Gen3LicenseUserMap, maxLicenseIds int) int {
	// Determine the next available licenseId [1..6], return 0 if no ids
	if len(activeGen3LicenseUserMaps) == 0 {
		return 1
	}
	var idInUsedIds bool
	for i := 1; i <= maxLicenseIds; i++ {
		idInUsedIds = false
		for _, v := range activeGen3LicenseUserMaps {
			if i == v.LicenseId {
				idInUsedIds = true
				break
			}
		}
		if !idInUsedIds {
			Config.Logger.Printf("Next available license id: %d", i)
			return i
		}
	}
	// No ids available
	return 0
}

var createGen3LicenseUserMap = func(dbconfig *DbConfig, userId string, licenseId int, container Container) (gen3LicenseUserMap Gen3LicenseUserMap, err error) {
	ctx := context.TODO()
	// Create a new user-license object and put in table

	targetEnvironment := os.Getenv("GEN3_ENDPOINT")
	// Maybe also put the global secondary index name in config

	itemId := uuid.New().String()
	currentUnixTime := int(time.Now().Unix())

	// create new Gen3LicenseUserMap
	newItem := Gen3LicenseUserMap{}
	newItem.LicenseType = container.License.LicenseType
	newItem.ItemId = itemId
	newItem.Environment = targetEnvironment
	newItem.UserId = userId
	newItem.LicenseId = licenseId
	newItem.IsActive = "True"
	newItem.FirstUsedTimestamp = currentUnixTime
	newItem.LastUsedTimestamp = currentUnixTime

	// marshall Gen3LicenseUserMap into dynamodb item
	item, err := attributevalue.MarshalMapWithOptions(newItem, encodeUsingJSONTags)
	if err != nil {
		Config.Logger.Printf("Error: could not marshal new item: %s", err)
		return newItem, err
	}
	// put item
	_, err = dbconfig.DynamoDb.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(Config.Config.LicenseUserMapsTable),
		Item:      item,
	})
	if err != nil {
		Config.Logger.Printf("Error: could not add item to table: %s", err)
		return newItem, err
	}
	// Return the new gen3-user-license item that we created; DynamoDB:putItem does not return new items.
	return newItem, nil
}

var setGen3LicenseUserInactive = func(dbconfig *DbConfig, itemId string) (Gen3LicenseUserMap, error) {
	ctx := context.TODO()
	// Update an item to mark as inactive

	targetEnvironment := os.Getenv("GEN3_ENDPOINT")
	// Maybe also put the global secondary index name in config

	isActive := "False"
	currentUnixTime := int(time.Now().Unix())
	// Mark the lastUsedTimestamp
	input := &dynamodb.UpdateItemInput{
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":active":      &types.AttributeValueMemberS{Value: isActive},
			":currentTime": &types.AttributeValueMemberN{Value: strconv.Itoa(currentUnixTime)},
		},
		TableName: aws.String(Config.Config.LicenseUserMapsTable),
		// Use the composite primary key: itemId, environment
		Key: map[string]types.AttributeValue{
			"itemId":      &types.AttributeValueMemberS{Value: itemId},
			"environment": &types.AttributeValueMemberS{Value: targetEnvironment},
		},
		// AWS docs are bad: 'UPDATED_NEW' is not an accepted value.
		// Allowable values are 'NONE' or 'ALL_OLD' and no new values are returned.
		ReturnValues:     types.ReturnValueUpdatedNew,
		UpdateExpression: aws.String("set isActive = :active, lastUsedTimestamp = :currentTime"),
	}

	res, err := dbconfig.DynamoDb.UpdateItem(ctx, input)
	if err != nil {
		Config.Logger.Printf("Error: could not update item in table: %s", err)
		return Gen3LicenseUserMap{}, err
	}

	var updatedItem Gen3LicenseUserMap
	err = attributevalue.UnmarshalMapWithOptions(res.Attributes, &updatedItem, decodeUsingJSONTags)
	if err != nil {
		Config.Logger.Printf("Error: could not unmarshal updated item: %s", err)
		return Gen3LicenseUserMap{}, err
	}

	return updatedItem, nil

}

// Get the file-path related configurations
func getLicenseFilePathConfigs() ([]LicenseInfo, error) {
	var config LicenseInfo
	var filePathConfigs []LicenseInfo

	for _, v := range Config.ContainersMap {
		if v.License.Enabled {
			err := validateContainerLicenseInfo(v.Name, v.License)
			if err != nil {
				return nil, err
			}
			config.FilePath = v.License.FilePath
			config.WorkspaceFlavor = v.License.WorkspaceFlavor
			config.G3autoName = v.License.G3autoName
			config.G3autoKey = v.License.G3autoKey
			filePathConfigs = append(filePathConfigs, config)
		}
	}
	return filePathConfigs, nil
}

var getG3autoInfoForFilepath = func(filePath string, configs []LicenseInfo) (string, string, bool) {
	for _, v := range configs {
		if filePath == v.FilePath {
			return v.G3autoName, v.G3autoKey, true
		}
	}
	return "", "", false
}

var getKubeClientSet = func() (clientset kubernetes.Interface, err error) {
	// Get the kubernetes client set
	kubeConfigPath := os.Getenv("HOME") + "/.kube/config"
	if _, err := os.Stat(kubeConfigPath); err == nil {
		// out of cluster, eg local
		config, err := clientcmd.BuildConfigFromFlags("", kubeConfigPath)
		if err != nil {
			Config.Logger.Printf("Error: Could not build config for out of cluster client, %s", err)
			return nil, err
		}
		clientset, err = kubernetes.NewForConfig(config)
		if err != nil {
			Config.Logger.Printf("Error: Could not create clientset for out of cluster client, %s", err)
			return nil, err
		}
	} else {
		// in cluster
		config, err := rest.InClusterConfig()
		if err != nil {
			Config.Logger.Printf("Error: Could not build config for in cluster client, %s", err)
			return nil, err
		}
		clientset, err = kubernetes.NewForConfig(config)
		if err != nil {
			Config.Logger.Printf("Error: Could not create clientset for in cluster client, %s", err)
			return nil, err
		}
	}

	return clientset, nil

}

var getLicenseString = func(Config *FullHatcheryConfig, hash string) (string, error) {
	// get the file_path and fileId from config
	containersMap, ok := Config.ContainersMap[hash]
	if !ok {
		Config.Logger.Printf("unable to find hash in Config: %v", hash)
		return "", errors.New("unable to find hash in Config:" + hash)
	}
	file_path := containersMap.License.FilePath

	filePathConfigs, err := getLicenseFilePathConfigs()
	if err != nil {
		Config.Logger.Printf("unable to get filepaths from config: %v", err)
		return "", err
	}
	g3autoName, g3autoKey, ok := getG3autoInfoForFilepath(file_path, filePathConfigs)
	if !ok {
		Config.Logger.Printf("could not get g3auto name and key for file-path '%s'", file_path)
		return "", err
	}
	// get license data from kubernetes secret
	clientset, err := getKubeClientSet()
	if err != nil {
		Config.Logger.Printf("unable to get kube client set: %v", err)
		return "", err
	}
	licenseValue, err := getLicenseFromKubernetes(clientset, g3autoName, g3autoKey)
	if err != nil {
		Config.Logger.Printf("unable to get license from kubernetes: %v", err)
		return "", err
	}
	licenseData := map[string]string{
		Config.ContainersMap[hash].License.G3autoKey: licenseValue,
	}
	licenseString, err := json.Marshal(licenseData)
	if err != nil {
		Config.Logger.Printf("unable to marshall license: %v", err)
		return "", err
	}

	return string(licenseString), nil
}

var getLicenseFromKubernetes = func(clientset kubernetes.Interface, g3autoName string, g3autoKey string) (licenseString string, err error) {
	// Read the gen3-license string from the g3auto kubernetes secret
	var namespace string
	var ok bool

	if namespace, ok = Config.Config.Sidecar.Env["NAMESPACE"]; ok {
		Config.Logger.Printf("Searching configured namespace for g3auto secret: %s", namespace)
	} else {
		Config.Logger.Printf("Error: namespace is not configured. Will try 'default'")
		namespace = "default"
	}

	//var secretsClient coreV1Types.SecretInterface
	secretsClient := clientset.CoreV1().Secrets(namespace)
	secret, err := secretsClient.Get(context.TODO(), g3autoName, metaV1.GetOptions{})
	if err != nil {
		Config.Logger.Printf("Error: could not get secret from kubernetes: %s", err)
		return "", err
	}
	licenseString = string(secret.Data[g3autoKey])
	// some g3auto secrets may have multiple strings separated by newlines
	licenseString = strings.Split(licenseString, "\n")[0]

	return licenseString, nil

}
