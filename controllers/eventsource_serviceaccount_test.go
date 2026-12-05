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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2/textlogger"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectsveltos/event-manager/api/v1beta1"
	"github.com/projectsveltos/event-manager/controllers"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/deployer"
)

// A RoleRequest can ask for the ServiceAccount representing a tenant admin to be created, in the managed cluster,
// in a namespace other than the Sveltos one. event-manager tells sveltos-agent which namespace by setting an
// annotation on the EventSource it deploys.
var _ = Describe("EventSource deployed for a tenant admin", func() {
	var (
		clusterNamespace string
		clusterName      string
		tenantNamespace  string
		tenantName       string
	)

	BeforeEach(func() {
		clusterNamespace = randomString()
		clusterName = randomString()
		tenantNamespace = randomString()
		tenantName = randomString()
	})

	getTenantLabels := func() map[string]string {
		return map[string]string{
			libsveltosv1beta1.ServiceAccountNamespaceLabel: tenantNamespace,
			libsveltosv1beta1.ServiceAccountNameLabel:      tenantName,
		}
	}

	// createRoleRequest creates a RoleRequest for the tenant admin, with the given status in the cluster
	createRoleRequest := func(managedClusterNamespace, cluster string, tenant string,
		status libsveltosv1beta1.SveltosFeatureStatus) {

		roleRequest := &libsveltosv1beta1.RoleRequest{
			ObjectMeta: metav1.ObjectMeta{Name: randomString()},
			Spec: libsveltosv1beta1.RoleRequestSpec{
				ServiceAccountNamespace:               tenantNamespace,
				ServiceAccountName:                    tenant,
				ManagedClusterServiceAccountNamespace: managedClusterNamespace,
			},
		}
		Expect(testEnv.Create(context.TODO(), roleRequest)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(testEnv.Delete(context.TODO(), roleRequest))).To(Succeed())
		})

		roleRequest.Status.ClusterInfo = []libsveltosv1beta1.ClusterInfo{
			{
				Cluster: corev1.ObjectReference{
					Namespace: clusterNamespace, Name: cluster,
					Kind: ClusterKind, APIVersion: clusterv1.GroupVersion.String(),
				},
				Status: status,
				// hash is a required field
				Hash: []byte(randomString()),
			},
		}
		Expect(testEnv.Status().Update(context.TODO(), roleRequest)).To(Succeed())

		Eventually(func() bool {
			current := &libsveltosv1beta1.RoleRequest{}
			err := testEnv.Get(context.TODO(), types.NamespacedName{Name: roleRequest.Name}, current)
			return err == nil && len(current.Status.ClusterInfo) == 1
		}, timeout, pollingInterval).Should(BeTrue())
	}

	Context("getManagedClusterServiceAccountNamespace", func() {
		getNamespace := func(labels map[string]string) (string, error) {
			return controllers.GetManagedClusterServiceAccountNamespace(context.TODO(), testEnv.Client,
				clusterNamespace, clusterName, libsveltosv1beta1.ClusterTypeCapi, labels)
		}

		It("returns an empty namespace when the EventSource was not created by a tenant admin", func() {
			createRoleRequest(randomString(), clusterName, tenantName, libsveltosv1beta1.SveltosStatusProvisioned)

			namespace, err := getNamespace(nil)
			Expect(err).To(BeNil())
			Expect(namespace).To(BeEmpty())
		})

		It("returns an empty namespace when no RoleRequest is deployed for the tenant admin in the cluster", func() {
			namespace, err := getNamespace(getTenantLabels())
			Expect(err).To(BeNil())
			Expect(namespace).To(BeEmpty())
		})

		It("returns the namespace asked by the RoleRequest deployed for the tenant admin in the cluster", func() {
			managedClusterNamespace := randomString()
			createRoleRequest(managedClusterNamespace, clusterName, tenantName, libsveltosv1beta1.SveltosStatusProvisioned)

			Eventually(func() string {
				namespace, err := getNamespace(getTenantLabels())
				Expect(err).To(BeNil())
				return namespace
			}, timeout, pollingInterval).Should(Equal(managedClusterNamespace))
		})

		It("returns an empty namespace when the RoleRequest does not ask for one", func() {
			createRoleRequest("", clusterName, tenantName, libsveltosv1beta1.SveltosStatusProvisioned)

			namespace, err := getNamespace(getTenantLabels())
			Expect(err).To(BeNil())
			Expect(namespace).To(BeEmpty())
		})

		It("ignores RoleRequests failing in the cluster, for another cluster or for another tenant admin", func() {
			createRoleRequest(randomString(), clusterName, tenantName, libsveltosv1beta1.SveltosStatusFailed)
			createRoleRequest(randomString(), randomString(), tenantName, libsveltosv1beta1.SveltosStatusProvisioned)
			createRoleRequest(randomString(), clusterName, randomString(), libsveltosv1beta1.SveltosStatusProvisioned)

			// RoleRequests are read from a cache: give it time to see all of them
			Consistently(func() string {
				namespace, err := getNamespace(getTenantLabels())
				Expect(err).To(BeNil())
				return namespace
			}, "5s", pollingInterval).Should(BeEmpty())
		})
	})

	Context("getEventSourceToDeploy: EventSource deployed in a pull mode cluster", func() {
		It("copies the labels of the tenant admin and sets the namespace of the ServiceAccount", func() {
			managedClusterNamespace := randomString()
			eventSource := &libsveltosv1beta1.EventSource{
				ObjectMeta: metav1.ObjectMeta{Name: randomString(), Labels: getTenantLabels()},
			}

			toDeploy := controllers.GetEventSourceToDeploy(eventSource, managedClusterNamespace)
			Expect(toDeploy.Labels).To(Equal(getTenantLabels()))
			Expect(toDeploy.Annotations).To(HaveKeyWithValue(
				libsveltosv1beta1.ManagedClusterServiceAccountNamespaceAnnotation, managedClusterNamespace))
			Expect(toDeploy.Annotations).To(HaveKey(libsveltosv1beta1.DeployedBySveltosAnnotation))
		})

		It("does not set the annotation when no RoleRequest chose a namespace, and does not copy the one of the tenant admin",
			func() {
				eventSource := &libsveltosv1beta1.EventSource{
					ObjectMeta: metav1.ObjectMeta{
						Name: randomString(), Labels: getTenantLabels(),
						Annotations: map[string]string{
							libsveltosv1beta1.ManagedClusterServiceAccountNamespaceAnnotation: randomString(),
						},
					},
				}

				toDeploy := controllers.GetEventSourceToDeploy(eventSource, "")
				Expect(toDeploy.Annotations).ToNot(HaveKey(libsveltosv1beta1.ManagedClusterServiceAccountNamespaceAnnotation))
			})
	})

	Context("deployEventSource", func() {
		// deploy creates a tenant admin EventSource in testEnv (management and managed cluster at once) with
		// the annotation set to forgedNamespace, and runs deployEventSource
		deploy := func(forgedNamespace string) *libsveltosv1beta1.EventSource {
			eventSource := &libsveltosv1beta1.EventSource{
				ObjectMeta: metav1.ObjectMeta{
					Name:   randomString(),
					Labels: getTenantLabels(),
					Annotations: map[string]string{
						libsveltosv1beta1.ManagedClusterServiceAccountNamespaceAnnotation: forgedNamespace,
					},
				},
				Spec: libsveltosv1beta1.EventSourceSpec{
					ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
						{Kind: randomString(), Group: randomString(), Version: randomString()},
					},
				},
			}
			Expect(testEnv.Create(context.TODO(), eventSource)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, eventSource)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(testEnv.Delete(context.TODO(), eventSource))).To(Succeed())
			})

			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: clusterNamespace}}
			Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

			cluster := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: clusterNamespace, Name: clusterName}}
			Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())
			createSecretWithKubeconfig(clusterNamespace, clusterName)

			return eventSource
		}

		getEventTrigger := func(eventSourceName string) *v1beta1.EventTrigger {
			eventTrigger := &v1beta1.EventTrigger{
				ObjectMeta: metav1.ObjectMeta{Name: randomString()},
				Spec:       v1beta1.EventTriggerSpec{EventSourceName: eventSourceName},
			}
			Expect(testEnv.Create(context.TODO(), eventTrigger)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, eventTrigger)).To(Succeed())
			Expect(addTypeInformationToObject(scheme, eventTrigger)).To(Succeed())
			return eventTrigger
		}

		It("sets the namespace chosen by the RoleRequest, whatever the tenant admin put in the annotation", func() {
			managedClusterNamespace := randomString()
			eventSource := deploy(randomString())
			createRoleRequest(managedClusterNamespace, clusterName, tenantName, libsveltosv1beta1.SveltosStatusProvisioned)
			eventTrigger := getEventTrigger(eventSource.Name)
			logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))

			Eventually(func() bool {
				err := controllers.DeployEventSource(context.TODO(), testEnv.Client, clusterNamespace, clusterName,
					libsveltosv1beta1.ClusterTypeCapi, eventTrigger, deployer.Options{}, logger)
				if err != nil {
					return false
				}
				current := &libsveltosv1beta1.EventSource{}
				if err := testEnv.Get(context.TODO(), types.NamespacedName{Name: eventSource.Name}, current); err != nil {
					return false
				}
				return current.Annotations[libsveltosv1beta1.ManagedClusterServiceAccountNamespaceAnnotation] ==
					managedClusterNamespace
			}, timeout, pollingInterval).Should(BeTrue())

			current := &libsveltosv1beta1.EventSource{}
			Expect(testEnv.Get(context.TODO(), types.NamespacedName{Name: eventSource.Name}, current)).To(Succeed())
			Expect(current.Labels).To(Equal(getTenantLabels()))
		})

		It("removes the annotation set by the tenant admin when no RoleRequest chose a namespace", func() {
			eventSource := deploy(randomString())
			eventTrigger := getEventTrigger(eventSource.Name)
			logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))

			Expect(controllers.DeployEventSource(context.TODO(), testEnv.Client, clusterNamespace, clusterName,
				libsveltosv1beta1.ClusterTypeCapi, eventTrigger, deployer.Options{}, logger)).To(Succeed())

			Eventually(func() bool {
				current := &libsveltosv1beta1.EventSource{}
				if err := testEnv.Get(context.TODO(), types.NamespacedName{Name: eventSource.Name}, current); err != nil {
					return false
				}
				_, hasAnnotation := current.Annotations[libsveltosv1beta1.ManagedClusterServiceAccountNamespaceAnnotation]
				_, deployedBySveltos := current.Annotations[libsveltosv1beta1.DeployedBySveltosAnnotation]
				return !hasAnnotation && deployedBySveltos
			}, timeout, pollingInterval).Should(BeTrue())
		})
	})
})
