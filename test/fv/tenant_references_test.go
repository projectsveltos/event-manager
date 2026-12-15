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

package fv_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/event-manager/api/v1beta1"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/roles"
)

const (
	tenantDataKey  = "key"
	consistentTime = "30s"
	getVerb        = "get"
	createVerb     = "create"
	patchVerb      = "patch"
	roleKind       = "Role"
	secretKind     = "Secret"

	configMapsResource = "configmaps"
)

// A tenant admin EventTrigger is one with the ServiceAccount labels set. The ConfigMaps it references in the
// generators are read as that ServiceAccount, and the ConfigMap instantiated from a generator never replaces one
// created for another EventTrigger.
var _ = Describe("Tenant EventTrigger generators", func() {
	const (
		namePrefix = "tenant-generators-"
	)

	// createSourceConfigMap creates, in the management cluster, a new namespace with a ConfigMap
	createSourceConfigMap := func(data string) *corev1.ConfigMap {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: randomString()}}
		Expect(k8sClient.Create(context.TODO(), ns)).To(Succeed())

		configMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: randomString()},
			Data:       map[string]string{tenantDataKey: data},
		}
		Byf("Creating ConfigMap %s/%s", configMap.Namespace, configMap.Name)
		Expect(k8sClient.Create(context.TODO(), configMap)).To(Succeed())
		return configMap
	}

	// allowReadingConfigMap lets the tenant ServiceAccount (a ServiceAccount in the management cluster)
	// read the ConfigMap
	allowReadingConfigMap := func(tenantNamespace, tenantName string, configMap *corev1.ConfigMap) {
		role := &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Namespace: configMap.Namespace, Name: randomString()},
			Rules: []rbacv1.PolicyRule{
				{APIGroups: []string{""}, Resources: []string{configMapsResource}, Verbs: []string{getVerb},
					ResourceNames: []string{configMap.Name}},
			},
		}
		Expect(k8sClient.Create(context.TODO(), role)).To(Succeed())

		roleBinding := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: configMap.Namespace, Name: randomString()},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: roleKind, Name: role.Name},
			Subjects: []rbacv1.Subject{
				{Kind: rbacv1.ServiceAccountKind, Namespace: tenantNamespace, Name: tenantName},
			},
		}
		Expect(k8sClient.Create(context.TODO(), roleBinding)).To(Succeed())
	}

	// allowTenantEventSource lets sveltos-agent evaluate, in the managed cluster, an EventSource deployed for
	// the tenant: the agent impersonates the ServiceAccount representing the tenant in the managed cluster
	allowTenantEventSource := func(workloadClient client.Client, tenantNamespace, tenantName, secretNamespace string) {
		saName := roles.GetServiceAccountNameInManagedCluster(tenantNamespace, tenantName)

		role := &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Namespace: secretNamespace, Name: randomString()},
			Rules: []rbacv1.PolicyRule{
				{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{getVerb, "list", "watch"}},
			},
		}
		Byf("Allowing ServiceAccount %s/%s to read Secrets in namespace %s in the managed cluster",
			sveltosNamespace, saName, secretNamespace)
		Expect(workloadClient.Create(context.TODO(), role)).To(Succeed())

		roleBinding := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: secretNamespace, Name: randomString()},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: roleKind, Name: role.Name},
			Subjects: []rbacv1.Subject{
				{Kind: rbacv1.ServiceAccountKind, Namespace: sveltosNamespace, Name: saName},
			},
		}
		Expect(workloadClient.Create(context.TODO(), roleBinding)).To(Succeed())
	}

	createEventSource := func(secretNamespace string) *libsveltosv1beta1.EventSource {
		eventSource := &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{Name: randomString()},
			Spec: libsveltosv1beta1.EventSourceSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{Group: "", Version: coreV1Version, Kind: secretKind, Namespace: secretNamespace},
				},
				CollectResources: true,
			},
		}
		Byf("Creating EventSource %s matching Secrets in namespace %s", eventSource.Name, secretNamespace)
		Expect(k8sClient.Create(context.TODO(), eventSource)).To(Succeed())
		return eventSource
	}

	getGeneratorEventTrigger := func(eventSourceName string, source *corev1.ConfigMap, nameFormat string,
		labels map[string]string) *v1beta1.EventTrigger {

		eventTrigger := getEventTrigger(namePrefix, eventSourceName, map[string]string{key: value}, nil)
		eventTrigger.Labels = labels
		eventTrigger.Spec.ConfigMapGenerator = []v1beta1.GeneratorReference{
			{
				Namespace:                      source.Namespace,
				Name:                           source.Name,
				InstantiatedResourceNameFormat: nameFormat,
			},
		}
		return eventTrigger
	}

	getTenantLabels := func(tenantNamespace, tenantName string) map[string]string {
		return map[string]string{
			libsveltosv1beta1.ServiceAccountNamespaceLabel: tenantNamespace,
			libsveltosv1beta1.ServiceAccountNameLabel:      tenantName,
		}
	}

	// waitForEventReport waits for the EventReport, with the matching Secret, to be in the management cluster
	waitForEventReport := func(eventSourceName string) {
		Byf("Verifying EventReport for EventSource %s is in the management cluster with matching resources",
			eventSourceName)
		Eventually(func() bool {
			currentEventReport := &libsveltosv1beta1.EventReport{}
			err := k8sClient.Get(context.TODO(),
				types.NamespacedName{
					Namespace: kindWorkloadCluster.GetNamespace(),
					Name:      getEventReportName(eventSourceName),
				}, currentEventReport)
			if err != nil {
				return false
			}
			return len(currentEventReport.Spec.Resources) != 0
		}, timeout, pollingInterval).Should(BeTrue())
	}

	configMapExists := func(namespace, name string) bool {
		err := k8sClient.Get(context.TODO(), types.NamespacedName{Namespace: namespace, Name: name}, &corev1.ConfigMap{})
		return err == nil
	}

	// getConfigMapData returns the data of the ConfigMap, an error if it does not exist
	getConfigMapData := func(namespace, name string) (map[string]string, error) {
		configMap := &corev1.ConfigMap{}
		err := k8sClient.Get(context.TODO(), types.NamespacedName{Namespace: namespace, Name: name}, configMap)
		if err != nil {
			return nil, err
		}
		return configMap.Data, nil
	}

	countClusterProfiles := func(eventTriggerName string) int {
		clusterProfileList := &configv1beta1.ClusterProfileList{}
		Expect(k8sClient.List(context.TODO(), clusterProfileList,
			client.MatchingLabels(getInstantiatedObjectLabels(eventTriggerName)))).To(Succeed())
		return len(clusterProfileList.Items)
	}

	deleteEventTrigger := func(eventTrigger *v1beta1.EventTrigger) {
		Byf("Deleting EventTrigger %s", eventTrigger.Name)
		currentEventTrigger := &v1beta1.EventTrigger{}
		Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: eventTrigger.Name},
			currentEventTrigger)).To(Succeed())
		Expect(k8sClient.Delete(context.TODO(), currentEventTrigger)).To(Succeed())
		verifyClusterProfilesAreGone(eventTrigger.Name)
	}

	deleteEventSource := func(eventSource *libsveltosv1beta1.EventSource) {
		Byf("Deleting EventSource %s", eventSource.Name)
		currentEventSource := &libsveltosv1beta1.EventSource{}
		Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: eventSource.Name},
			currentEventSource)).To(Succeed())
		Expect(k8sClient.Delete(context.TODO(), currentEventSource)).To(Succeed())
	}

	// The ConfigMap referenced in the generator is in the namespace of another tenant. While the tenant
	// ServiceAccount cannot read it, nothing is copied in the Sveltos namespace and no ClusterProfile is created.
	It("Reads the ConfigMap referenced by a generator as the tenant ServiceAccount", Label("FV"), func() {
		tenantNamespace := randomString()
		tenantName := randomString()
		secretNamespace := randomString()

		otherTenantConfigMap := createSourceConfigMap(randomString())
		copyName := randomString()

		eventSource := createEventSource(secretNamespace)
		eventTrigger := getGeneratorEventTrigger(eventSource.Name, otherTenantConfigMap, copyName,
			getTenantLabels(tenantNamespace, tenantName))
		Byf("Creating EventTrigger %s for tenant %s/%s", eventTrigger.Name, tenantNamespace, tenantName)
		Expect(k8sClient.Create(context.TODO(), eventTrigger)).To(Succeed())

		workloadClient, err := getKindWorkloadClusterKubeconfig()
		Expect(err).To(BeNil())

		createNamespaceAndSecret(workloadClient, secretNamespace)
		allowTenantEventSource(workloadClient, tenantNamespace, tenantName, secretNamespace)
		waitForEventReport(eventSource.Name)

		Byf("Verifying nothing is generated while the ServiceAccount cannot read ConfigMap %s/%s",
			otherTenantConfigMap.Namespace, otherTenantConfigMap.Name)
		Consistently(func() bool {
			return !configMapExists(sveltosNamespace, copyName) && countClusterProfiles(eventTrigger.Name) == 0
		}, consistentTime, pollingInterval).Should(BeTrue())

		Byf("Allowing ServiceAccount %s/%s to read ConfigMap %s/%s", tenantNamespace, tenantName,
			otherTenantConfigMap.Namespace, otherTenantConfigMap.Name)
		allowReadingConfigMap(tenantNamespace, tenantName, otherTenantConfigMap)

		Byf("Verifying the ConfigMap is copied in namespace %s and a ClusterProfile is created", sveltosNamespace)
		Eventually(func() bool {
			data, err := getConfigMapData(sveltosNamespace, copyName)
			if err != nil {
				return false
			}
			return data[tenantDataKey] == otherTenantConfigMap.Data[tenantDataKey] &&
				countClusterProfiles(eventTrigger.Name) == 1
		}, timeout, pollingInterval).Should(BeTrue())

		deleteEventTrigger(eventTrigger)
		deleteEventSource(eventSource)
	})

	// A tenant EventTrigger sets the name format to the name of the ConfigMap generated for a platform admin
	// EventTrigger. The ConfigMap is not replaced and the tenant ClusterProfile is never created.
	It("Does not replace the ConfigMap generated for another EventTrigger", Label("FV"), func() {
		tenantNamespace := randomString()
		tenantName := randomString()
		secretNamespace := randomString()
		sharedName := randomString()

		platformConfigMap := createSourceConfigMap("platform-" + randomString())
		platformEventSource := createEventSource(secretNamespace)
		platformEventTrigger := getGeneratorEventTrigger(platformEventSource.Name, platformConfigMap,
			sharedName, nil)
		Byf("Creating platform admin EventTrigger %s", platformEventTrigger.Name)
		Expect(k8sClient.Create(context.TODO(), platformEventTrigger)).To(Succeed())

		workloadClient, err := getKindWorkloadClusterKubeconfig()
		Expect(err).To(BeNil())

		createNamespaceAndSecret(workloadClient, secretNamespace)
		waitForEventReport(platformEventSource.Name)

		Byf("Verifying the platform admin EventTrigger generates ConfigMap %s/%s", sveltosNamespace, sharedName)
		Eventually(func() bool {
			data, err := getConfigMapData(sveltosNamespace, sharedName)
			if err != nil {
				return false
			}
			return data[tenantDataKey] == platformConfigMap.Data[tenantDataKey] &&
				countClusterProfiles(platformEventTrigger.Name) == 1
		}, timeout, pollingInterval).Should(BeTrue())

		// The tenant can read its own ConfigMap, so only the ownership of the copy stops it
		tenantConfigMap := createSourceConfigMap("tenant-" + randomString())
		allowReadingConfigMap(tenantNamespace, tenantName, tenantConfigMap)
		allowTenantEventSource(workloadClient, tenantNamespace, tenantName, secretNamespace)

		tenantEventSource := createEventSource(secretNamespace)
		tenantEventTrigger := getGeneratorEventTrigger(tenantEventSource.Name, tenantConfigMap, sharedName,
			getTenantLabels(tenantNamespace, tenantName))
		Byf("Creating tenant EventTrigger %s using the name format of the platform admin one", tenantEventTrigger.Name)
		Expect(k8sClient.Create(context.TODO(), tenantEventTrigger)).To(Succeed())
		waitForEventReport(tenantEventSource.Name)

		Byf("Verifying ConfigMap %s/%s is not replaced", sveltosNamespace, sharedName)
		Consistently(func() bool {
			data, err := getConfigMapData(sveltosNamespace, sharedName)
			if err != nil {
				return false
			}
			return data[tenantDataKey] == platformConfigMap.Data[tenantDataKey] &&
				countClusterProfiles(tenantEventTrigger.Name) == 0
		}, consistentTime, pollingInterval).Should(BeTrue())

		deleteEventTrigger(tenantEventTrigger)
		deleteEventSource(tenantEventSource)
		deleteEventTrigger(platformEventTrigger)
		deleteEventSource(platformEventSource)
	})

	// createNamespace creates a namespace in the management cluster
	createNamespace := func() string {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: randomString()}}
		Byf("Creating namespace %s", ns.Name)
		Expect(k8sClient.Create(context.TODO(), ns)).To(Succeed())
		return ns.Name
	}

	// allowCreatingConfigMaps lets the tenant ServiceAccount create ConfigMaps in the namespace: what event-manager
	// does as the ServiceAccount for an EventTrigger asking for the instantiated ConfigMaps to be created there
	allowCreatingConfigMaps := func(namespace, tenantNamespace, tenantName string) {
		role := &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: randomString()},
			Rules: []rbacv1.PolicyRule{
				{APIGroups: []string{""}, Resources: []string{configMapsResource}, Verbs: []string{getVerb, createVerb, patchVerb}},
			},
		}
		Byf("Allowing ServiceAccount %s/%s to create ConfigMaps in namespace %s", tenantNamespace, tenantName, namespace)
		Expect(k8sClient.Create(context.TODO(), role)).To(Succeed())

		roleBinding := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: randomString()},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: roleKind, Name: role.Name},
			Subjects: []rbacv1.Subject{
				{Kind: rbacv1.ServiceAccountKind, Namespace: tenantNamespace, Name: tenantName},
			},
		}
		Expect(k8sClient.Create(context.TODO(), roleBinding)).To(Succeed())
	}

	// A platform admin EventTrigger asks for the ConfigMap generated to be created in a namespace of its choice:
	// event-manager creates it there, with its own permissions.
	It("Creates the ConfigMap generated for a platform admin EventTrigger in the namespace it asks for", Label("FV"),
		func() {
			secretNamespace := randomString()
			targetNamespace := createNamespace()
			copyName := randomString()

			source := createSourceConfigMap(randomString())
			eventSource := createEventSource(secretNamespace)
			eventTrigger := getGeneratorEventTrigger(eventSource.Name, source, copyName, nil)
			eventTrigger.Spec.InstantiatedResourceNamespace = targetNamespace
			Byf("Creating platform admin EventTrigger %s creating the generated ConfigMap in namespace %s",
				eventTrigger.Name, targetNamespace)
			Expect(k8sClient.Create(context.TODO(), eventTrigger)).To(Succeed())

			workloadClient, err := getKindWorkloadClusterKubeconfig()
			Expect(err).To(BeNil())

			createNamespaceAndSecret(workloadClient, secretNamespace)
			waitForEventReport(eventSource.Name)

			Byf("Verifying ConfigMap %s is created in namespace %s and a ClusterProfile is created",
				copyName, targetNamespace)
			Eventually(func() bool {
				data, err := getConfigMapData(targetNamespace, copyName)
				if err != nil {
					return false
				}
				return data[tenantDataKey] == source.Data[tenantDataKey] &&
					countClusterProfiles(eventTrigger.Name) == 1
			}, timeout, pollingInterval).Should(BeTrue())

			Byf("Verifying ConfigMap %s is not created in namespace %s", copyName, sveltosNamespace)
			Expect(configMapExists(sveltosNamespace, copyName)).To(BeFalse())

			deleteEventTrigger(eventTrigger)
			deleteEventSource(eventSource)

			Byf("Verifying ConfigMap %s/%s is removed with the EventTrigger", targetNamespace, copyName)
			Eventually(func() bool {
				return !configMapExists(targetNamespace, copyName)
			}, timeout, pollingInterval).Should(BeTrue())
		})

	// A tenant admin EventTrigger asks for the ConfigMap generated to be created in a namespace of its choice:
	// event-manager creates it as the tenant ServiceAccount. While the ServiceAccount cannot create ConfigMaps in that
	// namespace nothing is created, and nothing is created in the Sveltos namespace instead.
	It("Creates the ConfigMap generated for a tenant EventTrigger, in the namespace it asks for, as the tenant ServiceAccount",
		Label("FV"), func() {
			tenantNamespace := randomString()
			tenantName := randomString()
			secretNamespace := randomString()
			targetNamespace := createNamespace()
			copyName := randomString()

			source := createSourceConfigMap(randomString())
			allowReadingConfigMap(tenantNamespace, tenantName, source)

			eventSource := createEventSource(secretNamespace)
			eventTrigger := getGeneratorEventTrigger(eventSource.Name, source, copyName,
				getTenantLabels(tenantNamespace, tenantName))
			eventTrigger.Spec.InstantiatedResourceNamespace = targetNamespace
			Byf("Creating EventTrigger %s for tenant %s/%s creating the generated ConfigMap in namespace %s",
				eventTrigger.Name, tenantNamespace, tenantName, targetNamespace)
			Expect(k8sClient.Create(context.TODO(), eventTrigger)).To(Succeed())

			workloadClient, err := getKindWorkloadClusterKubeconfig()
			Expect(err).To(BeNil())

			createNamespaceAndSecret(workloadClient, secretNamespace)
			allowTenantEventSource(workloadClient, tenantNamespace, tenantName, secretNamespace)
			waitForEventReport(eventSource.Name)

			Byf("Verifying nothing is generated while the ServiceAccount cannot create ConfigMaps in namespace %s",
				targetNamespace)
			Consistently(func() bool {
				return !configMapExists(targetNamespace, copyName) && !configMapExists(sveltosNamespace, copyName) &&
					countClusterProfiles(eventTrigger.Name) == 0
			}, consistentTime, pollingInterval).Should(BeTrue())

			allowCreatingConfigMaps(targetNamespace, tenantNamespace, tenantName)

			Byf("Verifying ConfigMap %s is created in namespace %s and a ClusterProfile is created",
				copyName, targetNamespace)
			Eventually(func() bool {
				data, err := getConfigMapData(targetNamespace, copyName)
				if err != nil {
					return false
				}
				return data[tenantDataKey] == source.Data[tenantDataKey] &&
					countClusterProfiles(eventTrigger.Name) == 1
			}, timeout, pollingInterval).Should(BeTrue())

			Byf("Verifying ConfigMap %s is not created in namespace %s", copyName, sveltosNamespace)
			Expect(configMapExists(sveltosNamespace, copyName)).To(BeFalse())

			deleteEventTrigger(eventTrigger)
			deleteEventSource(eventSource)
		})
})
