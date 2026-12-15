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

package controllers_test

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2/textlogger"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/event-manager/api/v1beta1"
	"github.com/projectsveltos/event-manager/controllers"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

const (
	sourceDataKey = "key"

	configMapsResource = "configmaps"
	roleKind           = "Role"
	getVerb            = "get"
	createVerb         = "create"
	patchVerb          = "patch"
)

// ConfigMaps/Secrets referenced by an EventTrigger created by a tenant admin are read as the tenant admin
// ServiceAccount. The ConfigMap/Secret instantiated from a generator never replaces one created for
// another EventTrigger.
var _ = Describe("EventTrigger referenced resources", func() {
	var (
		clusterNamespace string
		clusterName      string
		sourceNamespace  string
		eventReport      *libsveltosv1beta1.EventReport
		logger           = textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))
	)

	BeforeEach(func() {
		clusterNamespace = randomString()
		clusterName = randomString()
		sourceNamespace = randomString()

		for _, name := range []string{clusterNamespace, sourceNamespace} {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
			Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())
		}

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Namespace: clusterNamespace, Name: clusterName},
		}
		Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())

		clusterType := libsveltosv1beta1.ClusterTypeCapi
		eventReport = &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: clusterNamespace,
				Name:      randomString(),
				Labels:    libsveltosv1beta1.GetEventReportLabels(randomString(), clusterName, &clusterType),
			},
			Spec: libsveltosv1beta1.EventReportSpec{
				ClusterNamespace: clusterNamespace,
				ClusterName:      clusterName,
				ClusterType:      clusterType,
			},
		}
	})

	createSourceConfigMap := func() *corev1.ConfigMap {
		configMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceNamespace, Name: randomString()},
			Data:       map[string]string{sourceDataKey: randomString()},
		}
		Expect(testEnv.Create(context.TODO(), configMap)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, configMap)).To(Succeed())
		return configMap
	}

	getEventTrigger := func(source *corev1.ConfigMap, nameFormat string, labels map[string]string) *v1beta1.EventTrigger {
		return &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{Name: randomString(), Labels: labels},
			Spec: v1beta1.EventTriggerSpec{
				EventSourceName: randomString(),
				ConfigMapGenerator: []v1beta1.GeneratorReference{
					{
						Namespace:                      source.Namespace,
						Name:                           source.Name,
						InstantiatedResourceNameFormat: nameFormat,
					},
				},
			},
		}
	}

	// instantiate runs the generators the way event-manager does: referenced resources are read with
	// the client returned by GetReferenceClient
	instantiate := func(eventTrigger *v1beta1.EventTrigger) ([]libsveltosv1beta1.PolicyRef, error) {
		referenceClient, err := controllers.GetReferenceClient(testEnv.Client, eventTrigger)
		if err != nil {
			return nil, err
		}

		return controllers.InstantiateFromGeneratorsPerAllResource(context.TODO(), referenceClient, eventTrigger,
			eventReport, clusterNamespace, clusterName, libsveltosv1beta1.ClusterTypeCapi, logger)
	}

	It("validateEventTriggerAdmin requires both ServiceAccount labels, or none", func() {
		eventTrigger := &v1beta1.EventTrigger{ObjectMeta: metav1.ObjectMeta{Name: randomString()}}
		Expect(controllers.ValidateEventTriggerAdmin(eventTrigger)).To(Succeed())

		eventTrigger.Labels = map[string]string{
			libsveltosv1beta1.ServiceAccountNamespaceLabel: randomString(),
			libsveltosv1beta1.ServiceAccountNameLabel:      randomString(),
		}
		Expect(controllers.ValidateEventTriggerAdmin(eventTrigger)).To(Succeed())

		// An empty value must never be read as "platform admin"
		eventTrigger.Labels[libsveltosv1beta1.ServiceAccountNameLabel] = ""
		Expect(controllers.ValidateEventTriggerAdmin(eventTrigger)).ToNot(Succeed())

		eventTrigger.Labels = map[string]string{libsveltosv1beta1.ServiceAccountNameLabel: randomString()}
		Expect(controllers.ValidateEventTriggerAdmin(eventTrigger)).ToNot(Succeed())

		eventTrigger.Labels = map[string]string{libsveltosv1beta1.ServiceAccountNamespaceLabel: randomString()}
		Expect(controllers.ValidateEventTriggerAdmin(eventTrigger)).ToNot(Succeed())
	})

	It("getReferenceClient returns an error for incomplete ServiceAccount labels", func() {
		eventTrigger := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: map[string]string{
					libsveltosv1beta1.ServiceAccountNamespaceLabel: "",
					libsveltosv1beta1.ServiceAccountNameLabel:      "",
				},
			},
		}

		_, err := controllers.GetReferenceClient(testEnv.Client, eventTrigger)
		Expect(err).ToNot(BeNil())
	})

	It("a platform admin EventTrigger reads referenced resources with event-manager permissions", func() {
		source := createSourceConfigMap()
		eventTrigger := getEventTrigger(source, randomString(), nil)

		referenceClient, err := controllers.GetReferenceClient(testEnv.Client, eventTrigger)
		Expect(err).To(BeNil())
		Expect(referenceClient).To(BeIdenticalTo(testEnv.Client))

		instantiated, err := instantiate(eventTrigger)
		Expect(err).To(BeNil())
		Expect(len(instantiated)).To(Equal(1))
	})

	It("a tenant admin EventTrigger can only reference what its ServiceAccount can read", func() {
		source := createSourceConfigMap()

		tenantNamespace := randomString()
		tenantName := randomString()
		labels := map[string]string{
			libsveltosv1beta1.ServiceAccountNamespaceLabel: tenantNamespace,
			libsveltosv1beta1.ServiceAccountNameLabel:      tenantName,
		}
		copyName := randomString()
		eventTrigger := getEventTrigger(source, copyName, labels)

		// The ServiceAccount cannot read the ConfigMap in another tenant namespace
		_, err := instantiate(eventTrigger)
		Expect(err).ToNot(BeNil())
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "expected forbidden, got: %v", err)

		// Nothing was copied in the Sveltos namespace
		configMapList := &corev1.ConfigMapList{}
		Expect(testEnv.List(context.TODO(), configMapList,
			client.InNamespace(sveltosNamespace),
			client.MatchingLabels(controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName,
				eventTrigger.Name, nil, libsveltosv1beta1.ClusterTypeCapi)))).To(Succeed())
		Expect(configMapList.Items).To(BeEmpty())

		// Grant the ServiceAccount permission to read that ConfigMap
		role := &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceNamespace, Name: randomString()},
			Rules: []rbacv1.PolicyRule{
				{APIGroups: []string{""}, Resources: []string{configMapsResource}, Verbs: []string{getVerb},
					ResourceNames: []string{source.Name}},
			},
		}
		Expect(testEnv.Create(context.TODO(), role)).To(Succeed())
		roleBinding := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceNamespace, Name: randomString()},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: roleKind, Name: role.Name},
			Subjects: []rbacv1.Subject{
				{Kind: rbacv1.ServiceAccountKind, Namespace: tenantNamespace, Name: tenantName},
			},
		}
		Expect(testEnv.Create(context.TODO(), roleBinding)).To(Succeed())

		var instantiated []libsveltosv1beta1.PolicyRef
		Eventually(func() error {
			var err error
			instantiated, err = instantiate(eventTrigger)
			return err
		}, 30*time.Second, time.Second).Should(Succeed())

		// The object read as the ServiceAccount is not cached: it must still be instantiated as a ConfigMap
		Expect(len(instantiated)).To(Equal(1))
		Expect(instantiated[0].Kind).To(Equal(string(libsveltosv1beta1.ConfigMapReferencedResourceKind)))
		Expect(instantiated[0].Namespace).To(Equal(sveltosNamespace))
		Expect(instantiated[0].Name).To(Equal(copyName))

		// The copy is read from the cache, which can be behind
		copied := &corev1.ConfigMap{}
		Eventually(func() error {
			return testEnv.Get(context.TODO(), types.NamespacedName{Namespace: sveltosNamespace, Name: copyName}, copied)
		}, 10*time.Second, 200*time.Millisecond).Should(Succeed())
		Expect(copied.Data).To(Equal(source.Data))
	})

	It("an EventTrigger cannot replace a ConfigMap instantiated for another EventTrigger", func() {
		source := createSourceConfigMap()
		sharedName := randomString()

		platformEventTrigger := getEventTrigger(source, sharedName, nil)
		instantiated, err := instantiate(platformEventTrigger)
		Expect(err).To(BeNil())
		Expect(len(instantiated)).To(Equal(1))
		Expect(instantiated[0].Name).To(Equal(sharedName))

		// Another EventTrigger, with a different source, picks the same name
		otherSource := createSourceConfigMap()
		otherEventTrigger := getEventTrigger(otherSource, sharedName, nil)
		_, err = instantiate(otherEventTrigger)
		Expect(err).ToNot(BeNil())

		currentConfigMap := &corev1.ConfigMap{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: sveltosNamespace, Name: sharedName}, currentConfigMap)).To(Succeed())
		Expect(currentConfigMap.Data).To(Equal(source.Data))

		// The owner can still update it
		source.Data = map[string]string{sourceDataKey: randomString()}
		Expect(testEnv.Update(context.TODO(), source)).To(Succeed())
		// The cache must have the new content before instantiating
		Eventually(func() bool {
			cachedSource := &corev1.ConfigMap{}
			err := testEnv.Get(context.TODO(), types.NamespacedName{Namespace: source.Namespace, Name: source.Name}, cachedSource)
			return err == nil && cachedSource.Data[sourceDataKey] == source.Data[sourceDataKey]
		}, 10*time.Second, 200*time.Millisecond).Should(BeTrue())

		_, err = instantiate(platformEventTrigger)
		Expect(err).To(BeNil())
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: sveltosNamespace, Name: sharedName}, currentConfigMap)
			return err == nil && currentConfigMap.Data[sourceDataKey] == source.Data[sourceDataKey]
		}, 10*time.Second, 200*time.Millisecond).Should(BeTrue())
	})

	It("an EventTrigger cannot replace a ConfigMap in the Sveltos namespace it did not create", func() {
		existing := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: sveltosNamespace, Name: randomString()},
			Data:       map[string]string{sourceDataKey: randomString()},
		}
		Expect(testEnv.Create(context.TODO(), existing)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, existing)).To(Succeed())

		source := createSourceConfigMap()
		eventTrigger := getEventTrigger(source, existing.Name, nil)
		_, err := instantiate(eventTrigger)
		Expect(err).ToNot(BeNil())

		currentConfigMap := &corev1.ConfigMap{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: sveltosNamespace, Name: existing.Name}, currentConfigMap)).To(Succeed())
		Expect(currentConfigMap.Data).To(Equal(existing.Data))
	})

	createNamespace := func() string {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: randomString()}}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())
		return ns.Name
	}

	// allowTenant grants the ServiceAccount, in namespace, what rule says
	allowTenant := func(namespace, tenantNamespace, tenantName string, rule rbacv1.PolicyRule) {
		role := &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: randomString()},
			Rules:      []rbacv1.PolicyRule{rule},
		}
		Expect(testEnv.Create(context.TODO(), role)).To(Succeed())
		roleBinding := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: randomString()},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: roleKind, Name: role.Name},
			Subjects: []rbacv1.Subject{
				{Kind: rbacv1.ServiceAccountKind, Namespace: tenantNamespace, Name: tenantName},
			},
		}
		Expect(testEnv.Create(context.TODO(), roleBinding)).To(Succeed())
	}

	// listInstantiated returns the ConfigMaps in namespace instantiated for the EventTrigger
	listInstantiated := func(namespace string, eventTrigger *v1beta1.EventTrigger) []corev1.ConfigMap {
		configMapList := &corev1.ConfigMapList{}
		Expect(testEnv.List(context.TODO(), configMapList,
			client.InNamespace(namespace),
			client.MatchingLabels(controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName,
				eventTrigger.Name, nil, libsveltosv1beta1.ClusterTypeCapi)))).To(Succeed())
		return configMapList.Items
	}

	It("a platform admin EventTrigger creates the instantiated ConfigMap in the namespace the generator asks for", func() {
		source := createSourceConfigMap()
		targetNamespace := createNamespace()
		copyName := randomString()

		eventTrigger := getEventTrigger(source, copyName, nil)
		eventTrigger.Spec.InstantiatedResourceNamespace = targetNamespace

		instantiated, err := instantiate(eventTrigger)
		Expect(err).To(BeNil())
		Expect(len(instantiated)).To(Equal(1))
		Expect(instantiated[0].Namespace).To(Equal(targetNamespace))
		Expect(instantiated[0].Name).To(Equal(copyName))

		// The copy is read from the cache, which can be behind
		copied := &corev1.ConfigMap{}
		Eventually(func() error {
			return testEnv.Get(context.TODO(), types.NamespacedName{Namespace: targetNamespace, Name: copyName}, copied)
		}, 10*time.Second, 200*time.Millisecond).Should(Succeed())
		Expect(copied.Data).To(Equal(source.Data))

		err = testEnv.Get(context.TODO(), types.NamespacedName{Namespace: sveltosNamespace, Name: copyName},
			&corev1.ConfigMap{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		// When the instantiated ConfigMap is not in the list of the ones to keep, it is removed from the namespace
		// it was created in
		Eventually(func() int {
			return len(listInstantiated(targetNamespace, eventTrigger))
		}, 10*time.Second, 200*time.Millisecond).Should(Equal(1))

		Expect(controllers.RemoveConfigMaps(context.TODO(), testEnv.Client, clusterNamespace, clusterName,
			libsveltosv1beta1.ClusterTypeCapi, eventTrigger, eventReport,
			map[libsveltosv1beta1.PolicyRef]bool{}, logger)).To(Succeed())

		Eventually(func() int {
			return len(listInstantiated(targetNamespace, eventTrigger))
		}, 10*time.Second, 200*time.Millisecond).Should(Equal(0))
	})

	It("the namespace of the instantiated ConfigMap can be a template using the cluster", func() {
		source := createSourceConfigMap()
		copyName := randomString()

		eventTrigger := getEventTrigger(source, copyName, nil)
		eventTrigger.Spec.InstantiatedResourceNamespace = "{{ .Cluster.metadata.namespace }}"

		instantiated, err := instantiate(eventTrigger)
		Expect(err).To(BeNil())
		Expect(len(instantiated)).To(Equal(1))
		Expect(instantiated[0].Namespace).To(Equal(clusterNamespace))
		Expect(instantiated[0].Name).To(Equal(copyName))

		Eventually(func() error {
			return testEnv.Get(context.TODO(), types.NamespacedName{Namespace: clusterNamespace, Name: copyName},
				&corev1.ConfigMap{})
		}, 10*time.Second, 200*time.Millisecond).Should(Succeed())
	})

	It("a ConfigMap referenced in policyRefs as a template is instantiated in the namespace the EventTrigger asks for",
		func() {
			targetNamespace := createNamespace()

			template := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:   sourceNamespace,
					Name:        randomString(),
					Annotations: map[string]string{v1beta1.InstantiateAnnotation: "ok"},
				},
				Data: map[string]string{sourceDataKey: randomString()},
			}
			Expect(testEnv.Create(context.TODO(), template)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, template)).To(Succeed())

			eventTrigger := &v1beta1.EventTrigger{
				ObjectMeta: metav1.ObjectMeta{Name: randomString()},
				Spec: v1beta1.EventTriggerSpec{
					EventSourceName:               randomString(),
					InstantiatedResourceNamespace: targetNamespace,
					PolicyRefs: []configv1beta1.PolicyRef{
						{
							Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
							Namespace: template.Namespace,
							Name:      template.Name,
						},
					},
				},
			}

			clusterRef := &corev1.ObjectReference{
				Namespace: clusterNamespace, Name: clusterName,
				Kind: "Cluster", APIVersion: clusterv1.GroupVersion.String(),
			}
			labels := controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName, eventTrigger.Name,
				eventReport, libsveltosv1beta1.ClusterTypeCapi)

			localSet, remoteSet, err := controllers.InstantiateReferencedPolicyRefs(context.TODO(), testEnv.Client,
				eventTrigger, randomString(), eventTrigger, clusterRef, &controllers.CurrentObject{}, labels, logger)
			Expect(err).To(BeNil())

			// Depending on the deployment type, the reference is in the local or in the remote set
			instantiated := append(localSet, remoteSet...)
			Expect(len(instantiated)).To(Equal(1))

			// The ClusterProfile references the copy where it was created, not the Sveltos namespace
			Expect(instantiated[0].Namespace).To(Equal(targetNamespace))
			Expect(instantiated[0].Name).To(HavePrefix("sveltos-"))

			Eventually(func() error {
				return testEnv.Get(context.TODO(),
					types.NamespacedName{Namespace: targetNamespace, Name: instantiated[0].Name}, &corev1.ConfigMap{})
			}, 10*time.Second, 200*time.Millisecond).Should(Succeed())
		})

	It("a tenant admin EventTrigger creates the instantiated ConfigMap, in the namespace the generator asks for, "+
		"as its ServiceAccount", func() {

		source := createSourceConfigMap()
		targetNamespace := createNamespace()
		tenantNamespace := randomString()
		tenantName := randomString()
		copyName := randomString()

		eventTrigger := getEventTrigger(source, copyName, map[string]string{
			libsveltosv1beta1.ServiceAccountNamespaceLabel: tenantNamespace,
			libsveltosv1beta1.ServiceAccountNameLabel:      tenantName,
		})
		eventTrigger.Spec.InstantiatedResourceNamespace = targetNamespace

		// The ServiceAccount can read the ConfigMap of the generator, and nothing else
		allowTenant(sourceNamespace, tenantNamespace, tenantName, rbacv1.PolicyRule{
			APIGroups: []string{""}, Resources: []string{configMapsResource}, Verbs: []string{getVerb},
			ResourceNames: []string{source.Name},
		})

		// event-manager has the permission to create in the target namespace, the ServiceAccount does not
		Eventually(func() error {
			_, err := instantiate(eventTrigger)
			return err
		}, 30*time.Second, time.Second).Should(MatchError(ContainSubstring(
			fmt.Sprintf("in the namespace %q", targetNamespace))))
		Expect(listInstantiated(targetNamespace, eventTrigger)).To(BeEmpty())

		// The ServiceAccount can create there only if the namespace is chosen by the generator: nothing is created
		// in the Sveltos namespace even if the ServiceAccount is given no permission in that namespace
		allowTenant(targetNamespace, tenantNamespace, tenantName, rbacv1.PolicyRule{
			APIGroups: []string{""}, Resources: []string{configMapsResource}, Verbs: []string{getVerb, createVerb, patchVerb},
		})

		var instantiated []libsveltosv1beta1.PolicyRef
		Eventually(func() error {
			var err error
			instantiated, err = instantiate(eventTrigger)
			return err
		}, 30*time.Second, time.Second).Should(Succeed())

		Expect(len(instantiated)).To(Equal(1))
		Expect(instantiated[0].Kind).To(Equal(string(libsveltosv1beta1.ConfigMapReferencedResourceKind)))
		Expect(instantiated[0].Namespace).To(Equal(targetNamespace))
		Expect(instantiated[0].Name).To(Equal(copyName))

		// The copy is read from the cache, which can be behind
		copied := &corev1.ConfigMap{}
		Eventually(func() error {
			return testEnv.Get(context.TODO(), types.NamespacedName{Namespace: targetNamespace, Name: copyName}, copied)
		}, 10*time.Second, 200*time.Millisecond).Should(Succeed())
		Expect(copied.Data).To(Equal(source.Data))
	})

	It("a tenant admin EventTrigger cannot replace, in the namespace the generator asks for, a ConfigMap it did not "+
		"create", func() {

		source := createSourceConfigMap()
		targetNamespace := createNamespace()
		tenantNamespace := randomString()
		tenantName := randomString()

		existing := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: targetNamespace, Name: randomString()},
			Data:       map[string]string{sourceDataKey: randomString()},
		}
		Expect(testEnv.Create(context.TODO(), existing)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, existing)).To(Succeed())

		allowTenant(sourceNamespace, tenantNamespace, tenantName, rbacv1.PolicyRule{
			APIGroups: []string{""}, Resources: []string{configMapsResource}, Verbs: []string{getVerb},
			ResourceNames: []string{source.Name},
		})
		allowTenant(targetNamespace, tenantNamespace, tenantName, rbacv1.PolicyRule{
			APIGroups: []string{""}, Resources: []string{configMapsResource}, Verbs: []string{getVerb, createVerb, patchVerb},
		})

		eventTrigger := getEventTrigger(source, existing.Name, map[string]string{
			libsveltosv1beta1.ServiceAccountNamespaceLabel: tenantNamespace,
			libsveltosv1beta1.ServiceAccountNameLabel:      tenantName,
		})
		eventTrigger.Spec.InstantiatedResourceNamespace = targetNamespace

		Consistently(func() error {
			_, err := instantiate(eventTrigger)
			return err
		}, 5*time.Second, time.Second).ShouldNot(Succeed())

		currentConfigMap := &corev1.ConfigMap{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: targetNamespace, Name: existing.Name}, currentConfigMap)).To(Succeed())
		Expect(currentConfigMap.Data).To(Equal(existing.Data))
	})
})
