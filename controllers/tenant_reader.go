/*
Copyright 2026. projectsveltos.io. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"fmt"
	"sync"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1beta1 "github.com/projectsveltos/event-manager/api/v1beta1"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

// tenantReaders caches, per ServiceAccount (key: namespace/name), the client reading as that
// ServiceAccount. The entry never goes stale: the impersonated identity is derived from the key
// and the management cluster configuration does not change while the process runs.
var (
	tenantReaders sync.Map
)

// tenantReadClient is the client used to read what an EventTrigger references.
// A tenant EventTrigger is one with the ServiceAccount labels set.
//
// ConfigMaps, Secrets and Flux sources (configMapGenerator, secretGenerator, policyRefs,
// valuesFrom...) are read as the ServiceAccount, so Kubernetes RBAC decides what a tenant can
// reference. Any other read is done with the event-manager own permissions.
type tenantReadClient struct {
	// Client is the management cluster client: reads everything but the referenced resources
	client.Client
	// serviceAccountReader reads as the tenant ServiceAccount
	serviceAccountReader client.Client
}

func (t *tenantReadClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object,
	opts ...client.GetOption) error {

	if isReferencedResource(obj) {
		err := t.serviceAccountReader.Get(ctx, key, obj, opts...)
		if err != nil {
			return err
		}

		// The client is not cached: the object returned has no TypeMeta. The Kind of the referenced resource
		// is used (to decide if a ConfigMap or a Secret must be instantiated, to track it, ...).
		addTypeInformationToObject(t.Scheme(), obj)
		return nil
	}

	return t.Client.Get(ctx, key, obj, opts...)
}

// isReferencedResource returns true for the kinds a tenant can reference.
func isReferencedResource(obj client.Object) bool {
	switch obj.(type) {
	case *corev1.ConfigMap, *corev1.Secret,
		*sourcev1.GitRepository, *sourcev1.OCIRepository, *sourcev1.Bucket:

		return true
	default:
		return false
	}
}

// getEventTriggerAdmin returns the namespace and name of the ServiceAccount representing the tenant
// admin that created the EventTrigger. Both are empty for a platform admin.
func getEventTriggerAdmin(eventTrigger *v1beta1.EventTrigger) (namespace, name string) {
	if eventTrigger.Labels == nil {
		return "", ""
	}

	namespace = eventTrigger.Labels[libsveltosv1beta1.ServiceAccountNamespaceLabel]
	name = eventTrigger.Labels[libsveltosv1beta1.ServiceAccountNameLabel]
	return
}

// validateEventTriggerAdmin verifies the tenant identity carried by the EventTrigger labels.
// An EventTrigger with none of the labels is a platform admin one: nothing is impersonated.
// As soon as one of the labels is present, both must be set to a non empty value. An empty
// value must never be read as "no tenant": getEventTriggerAdmin would return an empty name
// and the event-manager own permissions would then be used instead of the ones of the tenant.
func validateEventTriggerAdmin(eventTrigger *v1beta1.EventTrigger) error {
	namespace, namespaceIsSet := eventTrigger.Labels[libsveltosv1beta1.ServiceAccountNamespaceLabel]
	name, nameIsSet := eventTrigger.Labels[libsveltosv1beta1.ServiceAccountNameLabel]

	if !namespaceIsSet && !nameIsSet {
		return nil
	}

	if namespace == "" || name == "" {
		return fmt.Errorf("labels %s and %s must both be set to a non empty value. Got %q and %q. "+
			"Remove both labels or set both. Nothing is deployed until fixed",
			libsveltosv1beta1.ServiceAccountNamespaceLabel, libsveltosv1beta1.ServiceAccountNameLabel,
			namespace, name)
	}

	return nil
}

// getReferenceClient returns the client to use to read the resources referenced by eventTrigger.
// When the EventTrigger has no ServiceAccount labels (platform admin), c is returned: nothing
// changes. Otherwise the referenced resources are read as the ServiceAccount.
func getReferenceClient(c client.Client, eventTrigger *v1beta1.EventTrigger) (client.Client, error) {
	if err := validateEventTriggerAdmin(eventTrigger); err != nil {
		return nil, err
	}

	adminNamespace, adminName := getEventTriggerAdmin(eventTrigger)
	if adminName == "" {
		return c, nil
	}

	serviceAccountReader, err := getServiceAccountReader(adminNamespace, adminName)
	if err != nil {
		return nil, err
	}

	return &tenantReadClient{Client: c, serviceAccountReader: serviceAccountReader}, nil
}

func getServiceAccountReader(serviceAccountNamespace, serviceAccountName string) (client.Client, error) {
	key := fmt.Sprintf("%s/%s", serviceAccountNamespace, serviceAccountName)
	if reader, ok := tenantReaders.Load(key); ok {
		return reader.(client.Client), nil
	}

	config := rest.CopyConfig(getManagementClusterConfig())
	config.Impersonate = rest.ImpersonationConfig{
		UserName: fmt.Sprintf("system:serviceaccount:%s:%s", serviceAccountNamespace, serviceAccountName),
	}

	// The mapper is shared with the management client: no discovery is needed to build this client
	managementClient := getManagementClusterClient()
	reader, err := client.New(config, client.Options{
		Scheme: managementClient.Scheme(),
		Mapper: managementClient.RESTMapper(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create client for ServiceAccount %s: %w", key, err)
	}

	tenantReaders.Store(key, reader)
	return reader, nil
}

// getInstantiationConfig returns the rest.Config used to create, in the management cluster, a ConfigMap/Secret
// instantiated from a referenced resource.
// A resource in the Sveltos namespace is created with the event-manager own permissions. When asTenant is true and
// the EventTrigger has the ServiceAccount labels (tenant admin), the resource is created as that ServiceAccount: the
// namespace is chosen by the tenant, so Kubernetes RBAC must decide where the tenant can create.
func getInstantiationConfig(eventTrigger *v1beta1.EventTrigger, asTenant bool) (*rest.Config, error) {
	if err := validateEventTriggerAdmin(eventTrigger); err != nil {
		return nil, err
	}

	adminNamespace, adminName := getEventTriggerAdmin(eventTrigger)
	if !asTenant || adminName == "" {
		return mgmtClusterConfig, nil
	}

	config := rest.CopyConfig(mgmtClusterConfig)
	config.Impersonate = rest.ImpersonationConfig{
		UserName: fmt.Sprintf("system:serviceaccount:%s:%s", adminNamespace, adminName),
	}

	return config, nil
}
