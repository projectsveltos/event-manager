/*
Copyright 2023-24. projectsveltos.io. All rights reserved.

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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/cloudevents/sdk-go/v2/event"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2/textlogger"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/event-manager/api/v1beta1"
	"github.com/projectsveltos/event-manager/controllers"
	"github.com/projectsveltos/event-manager/pkg/scope"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/clusterproxy"
	"github.com/projectsveltos/libsveltos/lib/deployer"
	fakedeployer "github.com/projectsveltos/libsveltos/lib/deployer/fake"
	"github.com/projectsveltos/libsveltos/lib/k8s_utils"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
)

const (
	ClusterKind                   = "Cluster"
	separator                     = "---\n"
	nginxDeploymentName           = "nginx-deployment"
	labelProduction               = "production"
	deploymentKind                = "Deployment"
	matchingResourceNamespaceTmpl = "{{ .MatchingResource.Namespace }}"
	policyKey                     = "policy"
)

var (
	nginxDepl = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
  namespace: %s
  labels:
    app: nginx
spec:
  replicas: 3
  selector:
    matchLabels:
      app: nginx
  template:
    metadata:
      labels:
        app: nginx
    spec:
      containers:
      - name: nginx
        image: nginx:1.14.2
        ports:
        - containerPort: 80`

	networkPolicy = `kind: NetworkPolicy
apiVersion: networking.k8s.io/v1
metadata:
  name: front-{{ .Resource.metadata.name }}
  namespace: {{ .Resource.metadata.namespace }}
spec:
  podSelector:
    matchLabels:
      {{ range $key, $value := .Resource.spec.selector }}
      {{ $key }}: {{ $value }}
      {{ end }}
  ingress:
    - from:
      - podSelector:
          matchLabels:
            app: wordpress
      ports:
        {{ range $port := .Resource.spec.ports }}
        - port: {{ $port.port }}
        {{ end }}`
)

var _ = Describe("EventTrigger deployer", func() {
	var logger logr.Logger

	BeforeEach(func() {
		logger = textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))
	})

	It("processEventTrigger queues job", func() {
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeCapi

		eventSource := &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.EventSourceSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Kind:    randomString(),
						Group:   randomString(),
						Version: randomString(),
					},
				},
			},
		}

		Expect(testEnv.Create(context.TODO(), eventSource)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, eventSource)).To(Succeed())

		eventTrigger := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: v1beta1.EventTriggerSpec{
				EventSourceName: eventSource.Name,
			},
		}
		Expect(testEnv.Create(context.TODO(), eventTrigger)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv, eventTrigger)).To(Succeed())

		eventTrigger.Status = v1beta1.EventTriggerStatus{
			MatchingClusterRefs: []corev1.ObjectReference{
				{
					Kind: ClusterKind, APIVersion: clusterv1.GroupVersion.String(),
					Namespace: clusterNamespace, Name: clusterName,
				},
			},
			ClusterInfo: []libsveltosv1beta1.ClusterInfo{},
		}
		Expect(testEnv.Status().Update(context.TODO(), eventTrigger)).To(Succeed())

		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: clusterNamespace,
			},
		}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv, ns)).To(Succeed())

		initialized := true
		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: clusterNamespace,
				Name:      clusterName,
			},
		}
		Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv, cluster)).To(Succeed())

		cluster.Status = clusterv1.ClusterStatus{
			Initialization: clusterv1.ClusterInitializationStatus{
				ControlPlaneInitialized: &initialized,
			},
		}
		Expect(testEnv.Status().Update(context.TODO(), cluster)).To(Succeed())

		createSecretWithKubeconfig(clusterNamespace, clusterName)

		dep := fakedeployer.GetClient(context.TODO(), logger, testEnv)
		controllers.RegisterFeatures(dep, logger)

		reconciler := controllers.EventTriggerReconciler{
			Client:           testEnv,
			Deployer:         dep,
			Scheme:           testEnv.Scheme(),
			Mux:              sync.Mutex{},
			ClusterMap:       make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToClusterMap:     make(map[types.NamespacedName]*libsveltosset.Set),
			EventTriggers:    make(map[corev1.ObjectReference]libsveltosv1beta1.Selector),
			EventSourceMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToEventSourceMap: make(map[types.NamespacedName]*libsveltosset.Set),
		}

		eScope, err := scope.NewEventTriggerScope(scope.EventTriggerScopeParams{
			Client:         testEnv,
			Logger:         logger,
			EventTrigger:   eventTrigger,
			ControllerName: controllerNameEventManager,
		})
		Expect(err).To(BeNil())

		currentCluster := &clusterv1.Cluster{}
		Expect(testEnv.Get(context.TODO(), types.NamespacedName{Namespace: clusterNamespace, Name: clusterName}, currentCluster)).To(Succeed())
		Expect(addTypeInformationToObject(testEnv.Scheme(), currentCluster)).To(Succeed())

		f := controllers.GetHandlersForFeature(v1beta1.FeatureEventTrigger)
		clusterInfo, err := controllers.ProcessEventTrigger(&reconciler, context.TODO(), eScope,
			controllers.GetKeyFromObject(testEnv.Scheme(), currentCluster), f, logger)
		Expect(err).To(BeNil())

		Expect(clusterInfo).ToNot(BeNil())
		Expect(clusterInfo.Status).To(Equal(libsveltosv1beta1.SveltosStatusProvisioning))

		// Expect job to be queued
		Expect(dep.IsInProgress(clusterNamespace, clusterName, eventTrigger.Name, v1beta1.FeatureEventTrigger,
			clusterType, false)).To(BeTrue())
	})

	It("deployEventTrigger queues job for ready cluster even when other clusters are missing or not ready", func() {
		eventSource := &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.EventSourceSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Kind:    randomString(),
						Group:   randomString(),
						Version: randomString(),
					},
				},
			},
		}
		Expect(testEnv.Create(context.TODO(), eventSource)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, eventSource)).To(Succeed())

		clusterNamespace := randomString()
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: clusterNamespace,
			},
		}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv, ns)).To(Succeed())

		// Referenced cluster that does not exist
		missingCluster := corev1.ObjectReference{
			Kind: libsveltosv1beta1.SveltosClusterKind, APIVersion: libsveltosv1beta1.GroupVersion.String(),
			Namespace: clusterNamespace, Name: randomString(),
		}

		// Existing cluster that is not ready (control plane not initialized)
		notReadyCluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: clusterNamespace,
				Name:      randomString(),
			},
		}
		Expect(testEnv.Create(context.TODO(), notReadyCluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv, notReadyCluster)).To(Succeed())

		// Existing cluster that is ready
		initialized := true
		readyCluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: clusterNamespace,
				Name:      randomString(),
			},
		}
		Expect(testEnv.Create(context.TODO(), readyCluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv, readyCluster)).To(Succeed())

		readyCluster.Status = clusterv1.ClusterStatus{
			Initialization: clusterv1.ClusterInitializationStatus{
				ControlPlaneInitialized: &initialized,
			},
		}
		Expect(testEnv.Status().Update(context.TODO(), readyCluster)).To(Succeed())
		createSecretWithKubeconfig(clusterNamespace, readyCluster.Name)

		Expect(addTypeInformationToObject(testEnv.Scheme(), notReadyCluster)).To(Succeed())
		Expect(addTypeInformationToObject(testEnv.Scheme(), readyCluster)).To(Succeed())
		notReadyClusterRef := controllers.GetKeyFromObject(testEnv.Scheme(), notReadyCluster)
		readyClusterRef := controllers.GetKeyFromObject(testEnv.Scheme(), readyCluster)

		eventTrigger := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: v1beta1.EventTriggerSpec{
				EventSourceName: eventSource.Name,
				ClusterRefs:     []corev1.ObjectReference{missingCluster, *notReadyClusterRef, *readyClusterRef},
			},
		}
		Expect(testEnv.Create(context.TODO(), eventTrigger)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv, eventTrigger)).To(Succeed())

		// Missing and not ready clusters come first: they must not prevent the ready one from being processed
		emptyHash := []byte(base64.StdEncoding.EncodeToString([]byte("empty")))
		eventTrigger.Status = v1beta1.EventTriggerStatus{
			MatchingClusterRefs: []corev1.ObjectReference{missingCluster, *notReadyClusterRef, *readyClusterRef},
			ClusterInfo: []libsveltosv1beta1.ClusterInfo{
				{Cluster: missingCluster, Hash: emptyHash},
				{Cluster: *notReadyClusterRef, Hash: emptyHash},
				{Cluster: *readyClusterRef, Hash: emptyHash},
			},
		}
		Expect(testEnv.Status().Update(context.TODO(), eventTrigger)).To(Succeed())

		dep := fakedeployer.GetClient(context.TODO(), logger, testEnv)
		controllers.RegisterFeatures(dep, logger)

		reconciler := controllers.EventTriggerReconciler{
			Client:           testEnv,
			Deployer:         dep,
			Scheme:           testEnv.Scheme(),
			Mux:              sync.Mutex{},
			ClusterMap:       make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToClusterMap:     make(map[types.NamespacedName]*libsveltosset.Set),
			EventTriggers:    make(map[corev1.ObjectReference]libsveltosv1beta1.Selector),
			EventSourceMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToEventSourceMap: make(map[types.NamespacedName]*libsveltosset.Set),
		}

		currentEventTrigger := &v1beta1.EventTrigger{}
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(), types.NamespacedName{Name: eventTrigger.Name}, currentEventTrigger)
			return err == nil && len(currentEventTrigger.Status.ClusterInfo) == 3
		}, timeout, pollingInterval).Should(BeTrue())

		eScope, err := scope.NewEventTriggerScope(scope.EventTriggerScopeParams{
			Client:         testEnv,
			Logger:         logger,
			EventTrigger:   currentEventTrigger,
			ControllerName: controllerNameEventManager,
		})
		Expect(err).To(BeNil())

		f := controllers.GetHandlersForFeature(v1beta1.FeatureEventTrigger)
		// Not all clusters are processed, so an error is expected
		Expect(controllers.DeployEventTrigger(&reconciler, context.TODO(), eScope, f, logger)).ToNot(Succeed())

		// Job for the ready cluster is queued
		Expect(dep.IsInProgress(readyCluster.Namespace, readyCluster.Name, eventTrigger.Name,
			v1beta1.FeatureEventTrigger, libsveltosv1beta1.ClusterTypeCapi, false)).To(BeTrue())

		// No job for the not ready cluster
		Expect(dep.IsInProgress(notReadyCluster.Namespace, notReadyCluster.Name, eventTrigger.Name,
			v1beta1.FeatureEventTrigger, libsveltosv1beta1.ClusterTypeCapi, false)).To(BeFalse())
	})

	It("eventTriggerHash returns current EventAddBasedAddOn hash", func() {
		clusterNamespace := randomString()

		configMap1 := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: randomString(),
			},
		}

		configMap2 := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: randomString(),
			},
		}

		secret1 := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: randomString(),
			},
		}

		secret2 := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: randomString(),
			},
		}

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: clusterNamespace,
			},
		}

		eventSource := &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}

		clusterType := libsveltosv1beta1.ClusterTypeCapi
		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:      eventSource.Name,
				Namespace: cluster.Namespace,
				Labels:    libsveltosv1beta1.GetEventReportLabels(eventSource.Name, cluster.Name, &clusterType),
			},
		}

		e := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: v1beta1.EventTriggerSpec{
				PolicyRefs: []configv1beta1.PolicyRef{
					{
						Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
						Name:      configMap1.Name,
						Namespace: configMap1.Namespace,
					},
					{
						Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
						Name:      configMap2.Name,
						Namespace: configMap2.Namespace,
					},
				},
				TemplateResourceRefs: []configv1beta1.TemplateResourceRef{
					{
						Resource: corev1.ObjectReference{
							Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
							Name:      secret1.Name,
							Namespace: secret1.Namespace,
						},
						Identifier: randomString(),
					},
					{
						Resource: corev1.ObjectReference{
							Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
							Name:      secret2.Name,
							Namespace: secret2.Namespace,
						},
						Identifier: randomString(),
					},
				},
				EventSourceName: eventSource.Name,
			},
		}

		initObjects := []client.Object{
			cluster,
			e,
			configMap1, configMap2,
			secret1, secret2,
			eventSource,
			eventReport,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()
		Expect(addTypeInformationToObject(c.Scheme(), cluster)).To(Succeed())

		expectedHash, err := controllers.EventTriggerHash(context.TODO(), c, e, getClusterRef(cluster), logger)
		Expect(err).To(BeNil())
		Expect(expectedHash).ToNot(BeNil())

		// hash must be idempotent
		for range 10 {
			hash, err := controllers.EventTriggerHash(context.TODO(), c, e, getClusterRef(cluster), logger)
			Expect(err).To(BeNil())
			Expect(reflect.DeepEqual(hash, expectedHash)).To(BeTrue())
		}

		// ClusterRefs order does not change the hash, ClusterRefs content does
		clusterRef1 := corev1.ObjectReference{Namespace: randomString(), Name: randomString(),
			Kind: libsveltosv1beta1.SveltosClusterKind, APIVersion: libsveltosv1beta1.GroupVersion.String()}
		clusterRef2 := corev1.ObjectReference{Namespace: randomString(), Name: randomString(),
			Kind: libsveltosv1beta1.SveltosClusterKind, APIVersion: libsveltosv1beta1.GroupVersion.String()}

		e.Spec.ClusterRefs = []corev1.ObjectReference{clusterRef1, clusterRef2}
		clusterRefsHash, err := controllers.EventTriggerHash(context.TODO(), c, e, getClusterRef(cluster), logger)
		Expect(err).To(BeNil())
		Expect(reflect.DeepEqual(clusterRefsHash, expectedHash)).To(BeFalse())

		e.Spec.ClusterRefs = []corev1.ObjectReference{clusterRef2, clusterRef1}
		hash, err := controllers.EventTriggerHash(context.TODO(), c, e, getClusterRef(cluster), logger)
		Expect(err).To(BeNil())
		Expect(reflect.DeepEqual(hash, clusterRefsHash)).To(BeTrue())

		e.Spec.ClusterRefs = nil

		// change the spec now
		e.Spec.DependsOn = []string{randomString()}
		hash, err = controllers.EventTriggerHash(context.TODO(), c, e, getClusterRef(cluster), logger)
		Expect(err).To(BeNil())
		Expect(reflect.DeepEqual(hash, expectedHash)).To(BeFalse())

		expectedHash = hash
		currentEvenReport := &libsveltosv1beta1.EventReport{}
		Expect(c.Get(context.TODO(),
			types.NamespacedName{Namespace: eventReport.Namespace, Name: eventReport.Name},
			currentEvenReport)).To(Succeed())
		// changing the EventReport does not change the hash
		currentEvenReport.Spec = libsveltosv1beta1.EventReportSpec{
			MatchingResources: []corev1.ObjectReference{
				{
					APIVersion: randomString(),
					Kind:       randomString(),
					Name:       randomString(),
					Namespace:  randomString(),
				},
			},
		}

		Expect(c.Update(context.TODO(), currentEvenReport)).To(Succeed())

		hash, err = controllers.EventTriggerHash(context.TODO(), c, e, getClusterRef(cluster), logger)
		Expect(err).To(BeNil())
		Expect(reflect.DeepEqual(hash, expectedHash)).To(BeTrue())
	})

	It("canProceed returns false without an error when the referenced cluster does not exist", func() {
		eventTrigger := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(eventTrigger).Build()

		reconciler := controllers.EventTriggerReconciler{
			Client: c,
			Scheme: c.Scheme(),
		}

		eScope, err := scope.NewEventTriggerScope(scope.EventTriggerScopeParams{
			Client:         c,
			Logger:         logger,
			EventTrigger:   eventTrigger,
			ControllerName: controllerNameEventManager,
		})
		Expect(err).To(BeNil())

		missingCluster := &corev1.ObjectReference{
			Namespace: randomString(), Name: randomString(),
			Kind: libsveltosv1beta1.SveltosClusterKind, APIVersion: libsveltosv1beta1.GroupVersion.String(),
		}

		proceed, err := controllers.CanProceed(&reconciler, context.TODO(), eScope, missingCluster, logger)
		Expect(err).To(BeNil())
		Expect(proceed).To(BeFalse())
	})

	It("getResources ", func() {
		//nolint: lll // this is a test
		eventReportYAML := `apiVersion: lib.projectsveltos.io/v1beta1
kind: EventReport
metadata:
  creationTimestamp: "2025-08-08T08:49:40Z"
  generation: 2
  labels:
    eventreport.projectsveltos.io/cluster-name: mgmt
    eventreport.projectsveltos.io/cluster-type: sveltos
    projectsveltos.io/eventsource-name: trust-bundle-propagation
  name: sveltos--trust-bundle-propagation--mgmt
  namespace: mgmt
  resourceVersion: "87772893"
  uid: edd11b32-e77e-459f-aca8-b50cb2af60bd
spec:
  clusterName: mgmt
  clusterNamespace: mgmt
  clusterType: Sveltos
  eventSourceName: trust-bundle-propagation
  matchingResources:
  - apiVersion: v1
    kind: ConfigMap
    name: linkerd-identity-trust-roots
    namespace: linkerd
  resources: eyJhcGlWZXJzaW9uIjoidjEiLCJkYXRhIjp7ImNhLWJ1bmRsZS5jcnQiOiItLS0tLUJFR0lOIENFUlRJRklDQVRFLS0tLS1cbk1JSUJuVENDQVVPZ0F3SUJBZ0lSQUt2KzhzWmpsV2RrdUJ6bnFaTExocnN3Q2dZSUtvWkl6ajBFQXdJd0xqRXNcbk1Db0dBMVVFQXhNaloyeHZZbUZzTFRFdGNtOXZkQzVzYVc1clpYSmtMbU5zZFhOMFpYSXViRzlqWVd3d0hoY05cbk1qVXdPREE0TURRd05qSTBXaGNOTWpVeE1UQTJNRFF3TmpJMFdqQXVNU3d3S2dZRFZRUURFeU5uYkc5aVlXd3Rcbk1TMXliMjkwTG14cGJtdGxjbVF1WTJ4MWMzUmxjaTVzYjJOaGJEQlpNQk1HQnlxR1NNNDlBZ0VHQ0NxR1NNNDlcbkF3RUhBMElBQkJudkQ1Wm5DTExNcGlzY0pheFdZQXYvclhBZ0c2NU9kb3FOUmZsTVdwUWRNcDQyYmZpdlU4d1dcbkwzUFAwYmRMREdlWGNtaE1NNW9HSm5Ob3ZwLzZCdUdqUWpCQU1BNEdBMVVkRHdFQi93UUVBd0lDcERBUEJnTlZcbkhSTUJBZjhFQlRBREFRSC9NQjBHQTFVZERnUVdCQlFoZUpJNWpIamtCaDkxOXFzUmJHdUNDdXJsRERBS0JnZ3Fcbmhrak9QUVFEQWdOSUFEQkZBaUJ4V3dxZDFkK2x2UnBxSytMdTRYSVdjUGQvVjMydlZTV2E4MGVQcHNVa0JnSWhcbkFPZ0xjeWN0WUtSMUFEWFA3UHF3dElIbzhlMU9NN0xGTXp0Q21Cd3hPMks0XG4tLS0tLUVORCBDRVJUSUZJQ0FURS0tLS0tXG4tLS0tLUJFR0lOIENFUlRJRklDQVRFLS0tLS1cbk1JSUJuRENDQVVLZ0F3SUJBZ0lRU3hwRGFkYzRYMWZEQ0licjZVdENyREFLQmdncWhrak9QUVFEQWpBdU1Td3dcbktnWURWUVFERXlObmJHOWlZV3d0TnkxeWIyOTBMbXhwYm10bGNtUXVZMngxYzNSbGNpNXNiMk5oYkRBZUZ3MHlcbk5UQTRNRGd3TkRBMk16UmFGdzB5TlRFeE1EWXdOREEyTXpSYU1DNHhMREFxQmdOVkJBTVRJMmRzYjJKaGJDMDNcbkxYSnZiM1F1YkdsdWEyVnlaQzVqYkhWemRHVnlMbXh2WTJGc01Ga3dFd1lIS29aSXpqMENBUVlJS29aSXpqMERcbkFRY0RRZ0FFblBSRXlkUjVyQlJDNGwyZzJBTEkrNWd3Qi9QenZzUndYS3pSc3Bsc1pBbkU3MjZMYlRjdUZ3TFFcbnVmUjZ0WHA2ZzhCcEtLWXhBY2plSlJURjVQSW5pYU5DTUVBd0RnWURWUjBQQVFIL0JBUURBZ0trTUE4R0ExVWRcbkV3RUIvd1FGTUFNQkFmOHdIUVlEVlIwT0JCWUVGRXVyRnoyU0ZDZlFWbm5KajJLM0JjdkNjdlhxTUFvR0NDcUdcblNNNDlCQU1DQTBnQU1FVUNJUUNVR1NjSHJTWmtQblR6UHBtSjdRaGcvQ1RkaEZmL0ZSQVdDTjZHdGc5VERnSWdcbkxXcTRFdGUySFVNQzZObG1WZkxEWmxUcGt1NUpZbnczN0t5Z1lzTUJzRXc9XG4tLS0tLUVORCBDRVJUSUZJQ0FURS0tLS0tXG4tLS0tLUJFR0lOIENFUlRJRklDQVRFLS0tLS1cbk1JSUJuVENDQVVPZ0F3SUJBZ0lSQU91Y0ZQZEVnRHdaMzBLT3N1dm9qdzh3Q2dZSUtvWkl6ajBFQXdJd0xqRXNcbk1Db0dBMVVFQXhNaloyeHZZbUZzTFRrdGNtOXZkQzVzYVc1clpYSmtMbU5zZFhOMFpYSXViRzlqWVd3d0hoY05cbk1qVXdPREE0TURRd05qTTNXaGNOTWpVeE1UQTJNRFF3TmpNM1dqQXVNU3d3S2dZRFZRUURFeU5uYkc5aVlXd3Rcbk9TMXliMjkwTG14cGJtdGxjbVF1WTJ4MWMzUmxjaTVzYjJOaGJEQlpNQk1HQnlxR1NNNDlBZ0VHQ0NxR1NNNDlcbkF3RUhBMElBQkt2dkFvbzkyK3J5NzdmYlpPNlpBdjJ4YmhIN0pkdGMyaE52R29TOGxwVjAxQUFqbkF5MWxRYjRcbjBVQk9heXZpQ2dTZEcwZzBTdnI5Qmh1QWE1TENwcjJqUWpCQU1BNEdBMVVkRHdFQi93UUVBd0lDcERBUEJnTlZcbkhSTUJBZjhFQlRBREFRSC9NQjBHQTFVZERnUVdCQlJQTkp2emh5a1hwQ3RibFlnN2ZoRUhaaGlRd2pBS0JnZ3Fcbmhrak9QUVFEQWdOSUFEQkZBaUFrVlVTWXBmcVpjWFVQSGtQb3VRTnZhTzY5UklZU0xpZEhKcjA5ZHF6dDhnSWhcbkFLVkZZK3ZqWGdSa1ZlWXRKUGdRKzJoUnJXY3dNRUtTdWFwY3NKamJLTDFYXG4tLS0tLUVORCBDRVJUSUZJQ0FURS0tLS0tXG4tLS0tLUJFR0lOIENFUlRJRklDQVRFLS0tLS1cbk1JSUJuRENDQVVLZ0F3SUJBZ0lRUTUzY2JxUVMwbDh5RVFyWGFQc0pLekFLQmdncWhrak9QUVFEQWpBdU1Td3dcbktnWURWUVFERXlObmJHOWlZV3d0TlMxeWIyOTBMbXhwYm10bGNtUXVZMngxYzNSbGNpNXNiMk5oYkRBZUZ3MHlcbk5UQTRNRGd3TkRBMk16RmFGdzB5TlRFeE1EWXdOREEyTXpGYU1DNHhMREFxQmdOVkJBTVRJMmRzYjJKaGJDMDFcbkxYSnZiM1F1YkdsdWEyVnlaQzVqYkhWemRHVnlMbXh2WTJGc01Ga3dFd1lIS29aSXpqMENBUVlJS29aSXpqMERcbkFRY0RRZ0FFU0I4Z1dwaGhhWHdaL2hTdVpPYlFaelRTYkk2ZjNGcTRjbmhXY05sVGR3MzdBR2g2Z2E3WStmd3JcbnY2U2VUaVhLdEY4UkIvMktUckVzOXkwNzErMEhKS05DTUVBd0RnWURWUjBQQVFIL0JBUURBZ0trTUE4R0ExVWRcbkV3RUIvd1FGTUFNQkFmOHdIUVlEVlIwT0JCWUVGSXkzOGJHNmZrU1ZXK1FCTldiSmFoclRsZEx4TUFvR0NDcUdcblNNNDlCQU1DQTBnQU1FVUNJRWNBVHZPL3dLem1BanVZUENJZVhlM0hrZS90Zk9uWG9sWUd6RjBrWmREaEFpRUFcbm9pd2hqckRGLy8ranlOaHB6RkpHTkJCZDNjbXluVFpSc3JCeHR6MFZHYTQ9XG4tLS0tLUVORCBDRVJUSUZJQ0FURS0tLS0tXG4tLS0tLUJFR0lOIENFUlRJRklDQVRFLS0tLS1cbk1JSUJtekNDQVVLZ0F3SUJBZ0lRT0ZqdFc0L0NmMGEzcnU4MExtbHc1akFLQmdncWhrak9QUVFEQWpBdU1Td3dcbktnWURWUVFERXlObmJHOWlZV3d0TWkxeWIyOTBMbXhwYm10bGNtUXVZMngxYzNSbGNpNXNiMk5oYkRBZUZ3MHlcbk5UQTRNRGd3TkRBMk1qZGFGdzB5TlRFeE1EWXdOREEyTWpkYU1DNHhMREFxQmdOVkJBTVRJMmRzYjJKaGJDMHlcbkxYSnZiM1F1YkdsdWEyVnlaQzVqYkhWemRHVnlMbXh2WTJGc01Ga3dFd1lIS29aSXpqMENBUVlJS29aSXpqMERcbkFRY0RRZ0FFQ1Z0dlZXSHNqTEdWZGZiMkErZjVkbFg5NGhuNHdrOU81NHhZZzlCR0cxK1dlUklFRWNLOHBtU2VcbjJ1SGc4ZnBoQmxqNTFrNmRwVkdOSUt1MXRqRWZTcU5DTUVBd0RnWURWUjBQQVFIL0JBUURBZ0trTUE4R0ExVWRcbkV3RUIvd1FGTUFNQkFmOHdIUVlEVlIwT0JCWUVGQTdUSmRhN2xrc3NaSWNCRDhWd2t5eGhKMyszTUFvR0NDcUdcblNNNDlCQU1DQTBjQU1FUUNJRytFYVhWSHFKZGNkbnkvZjFyWVgwZVEvRlpzdmt3clJLdDJsVnNQNms0N0FpQndcblhDZ3RGaGRYYnluS1d5dTAwQisyKzRsOXpCWnpyb3dScXJPVWpaOUo2dz09XG4tLS0tLUVORCBDRVJUSUZJQ0FURS0tLS0tXG4tLS0tLUJFR0lOIENFUlRJRklDQVRFLS0tLS1cbk1JSUJuRENDQVVLZ0F3SUJBZ0lRRFNVV2ZYNkg1anhTSU8rWGpHeTZ0VEFLQmdncWhrak9QUVFEQWpBdU1Td3dcbktnWURWUVFERXlObmJHOWlZV3d0TUMxeWIyOTBMbXhwYm10bGNtUXVZMngxYzNSbGNpNXNiMk5oYkRBZUZ3MHlcbk5UQTRNRGd3TkRBMk1qVmFGdzB5TlRFeE1EWXdOREEyTWpWYU1DNHhMREFxQmdOVkJBTVRJMmRzYjJKaGJDMHdcbkxYSnZiM1F1YkdsdWEyVnlaQzVqYkhWemRHVnlMbXh2WTJGc01Ga3dFd1lIS29aSXpqMENBUVlJS29aSXpqMERcbkFRY0RRZ0FFb25iUlA5OWUwa3hkRy95MTFnRFNWZUlPTS9zMWpJOWhRRk5JNHhnUE9Pam9tV293SXd0blpuZnVcbk9kaDcyTFBXWkJPNmNZaFRxN01TRGN0ZFRiUEhJcU5DTUVBd0RnWURWUjBQQVFIL0JBUURBZ0trTUE4R0ExVWRcbkV3RUIvd1FGTUFNQkFmOHdIUVlEVlIwT0JCWUVGRlBDaUUvTUxLK0ltdW54ekd4WkdaeHhjSVdyTUFvR0NDcUdcblNNNDlCQU1DQTBnQU1FVUNJQmNUWkF0QzdxWWZ5QnA4NEtZRGNUQS9RL2RiQ1l3ZnlLc3IvSENVODhBaEFpRUFcbjJlTTlFQlJFSHpEWldhLzdvRGFzbU9KTlFTa1FZWVhZa1pvK3Bzcm9LK3c9XG4tLS0tLUVORCBDRVJUSUZJQ0FURS0tLS0tXG4tLS0tLUJFR0lOIENFUlRJRklDQVRFLS0tLS1cbk1JSUJuVENDQVVPZ0F3SUJBZ0lSQVBudkxTWGhSc2U4Q1RSbnFqNmM4b013Q2dZSUtvWkl6ajBFQXdJd0xqRXNcbk1Db0dBMVVFQXhNaloyeHZZbUZzTFRRdGNtOXZkQzVzYVc1clpYSmtMbU5zZFhOMFpYSXViRzlqWVd3d0hoY05cbk1qVXdPREE0TURRd05qSTJXaGNOTWpVeE1UQTJNRFF3TmpJMldqQXVNU3d3S2dZRFZRUURFeU5uYkc5aVlXd3Rcbk5DMXliMjkwTG14cGJtdGxjbVF1WTJ4MWMzUmxjaTVzYjJOaGJEQlpNQk1HQnlxR1NNNDlBZ0VHQ0NxR1NNNDlcbkF3RUhBMElBQkNOM1JCTksvQUMrcENkbkpoOXdZOSsrOTE3V00wSEpROWpscjRLWWpDMEpFU3h0eGJINHN6cVFcbk1SOU9NbXkrQ1haYUNDSHltYkUxL1FpbzRpOXV2RXVqUWpCQU1BNEdBMVVkRHdFQi93UUVBd0lDcERBUEJnTlZcbkhSTUJBZjhFQlRBREFRSC9NQjBHQTFVZERnUVdCQlNFZ0RvejRtNkR1dlJ1eDE2cUJQdEs2TENvU3pBS0JnZ3Fcbmhrak9QUVFEQWdOSUFEQkZBaUVBNG9tRjIwbHR1YkNpZ0I3WXcxdVNSS2h2MklQMjZFWFUvSEtvZjhjY1N5NENcbklHVUd4ZjZaZzV2QjlEaG9Ma0piY2VtUElLSnRVLzNWdzdOV0tNdnJ6WjlLXG4tLS0tLUVORCBDRVJUSUZJQ0FURS0tLS0tXG4tLS0tLUJFR0lOIENFUlRJRklDQVRFLS0tLS1cbk1JSUJuRENDQVVLZ0F3SUJBZ0lRT2FaRnc4eVRnWTBqbFlkbkFVK3pwekFLQmdncWhrak9QUVFEQWpBdU1Td3dcbktnWURWUVFERXlObmJHOWlZV3d0TmkxeWIyOTBMbXhwYm10bGNtUXVZMngxYzNSbGNpNXNiMk5oYkRBZUZ3MHlcbk5UQTRNRGd3TkRBMk16RmFGdzB5TlRFeE1EWXdOREEyTXpGYU1DNHhMREFxQmdOVkJBTVRJMmRzYjJKaGJDMDJcbkxYSnZiM1F1YkdsdWEyVnlaQzVqYkhWemRHVnlMbXh2WTJGc01Ga3dFd1lIS29aSXpqMENBUVlJS29aSXpqMERcbkFRY0RRZ0FFa3VCMFpEblBuUUxyaGVnZ1gwSmpaeHg5SllXcHp2aUx6VVVwWkhtU1VvU29jbC9rbnhzM2JxNWVcbjZnWVBFUk50bXUxZFhxOVZjUlg0WkpzT2k2R0dVS05DTUVBd0RnWURWUjBQQVFIL0JBUURBZ0trTUE4R0ExVWRcbkV3RUIvd1FGTUFNQkFmOHdIUVlEVlIwT0JCWUVGRXYvRFlxVE1wMExGelI0MDNpTDZEdzZIK1RITUFvR0NDcUdcblNNNDlCQU1DQTBnQU1FVUNJUUNhTmNwK1VDYnNMdmpLbFIwM0VObFROamNZY3JoL0U5eStEeitnVEYzdldnSWdcblN0ZDhlazg4MXNVMGhGRUlTWW04bG5mWGpXM2Zna0tMVXo5UkNNWW5KNDQ9XG4tLS0tLUVORCBDRVJUSUZJQ0FURS0tLS0tXG4tLS0tLUJFR0lOIENFUlRJRklDQVRFLS0tLS1cbk1JSUJuVENDQVVPZ0F3SUJBZ0lSQUtvWitMUEhIejhqS2t1bTJTc1BaL013Q2dZSUtvWkl6ajBFQXdJd0xqRXNcbk1Db0dBMVVFQXhNaloyeHZZbUZzTFRndGNtOXZkQzVzYVc1clpYSmtMbU5zZFhOMFpYSXViRzlqWVd3d0hoY05cbk1qVXdPREE0TURRd05qTTFXaGNOTWpVeE1UQTJNRFF3TmpNMVdqQXVNU3d3S2dZRFZRUURFeU5uYkc5aVlXd3Rcbk9DMXliMjkwTG14cGJtdGxjbVF1WTJ4MWMzUmxjaTVzYjJOaGJEQlpNQk1HQnlxR1NNNDlBZ0VHQ0NxR1NNNDlcbkF3RUhBMElBQkVjbkxtY2JsYmI5TUVWZDN3UjdnOVRYVjlGUStlMzI3RzBMTEZGWjNHamtHcWNxMk9TUVVkdVBcbm5DQTRnc1NlMGhvRXRGOUFJSnF5eXJxT2N1Y2lNbHFqUWpCQU1BNEdBMVVkRHdFQi93UUVBd0lDcERBUEJnTlZcbkhSTUJBZjhFQlRBREFRSC9NQjBHQTFVZERnUVdCQlJ5NG1sZGpRbjNRZkFCcEUrSzhlb1lKYVZiMHpBS0JnZ3Fcbmhrak9QUVFEQWdOSUFEQkZBaUJPbE5oakdpNXVwSkZZVG9yN1hydjgvYURWRFJCNWpYc1MvRHpYL1dwZW9nSWhcbkFNUHc5Mmd4M1A5SU80LzVhaWxpYkpBTm1zekxvd1JIZjlzZERXZmVITkNxXG4tLS0tLUVORCBDRVJUSUZJQ0FURS0tLS0tXG4tLS0tLUJFR0lOIENFUlRJRklDQVRFLS0tLS1cbk1JSUJuRENDQVVLZ0F3SUJBZ0lRZmhsUktwcFNkbmgvb2NaNnBGa0FWREFLQmdncWhrak9QUVFEQWpBdU1Td3dcbktnWURWUVFERXlObmJHOWlZV3d0TXkxeWIyOTBMbXhwYm10bGNtUXVZMngxYzNSbGNpNXNiMk5oYkRBZUZ3MHlcbk5UQTRNRGd3TkRBMk1qaGFGdzB5TlRFeE1EWXdOREEyTWpoYU1DNHhMREFxQmdOVkJBTVRJMmRzYjJKaGJDMHpcbkxYSnZiM1F1YkdsdWEyVnlaQzVqYkhWemRHVnlMbXh2WTJGc01Ga3dFd1lIS29aSXpqMENBUVlJS29aSXpqMERcbkFRY0RRZ0FFd2JnWEdDT1J2S0Q2WFpOenhyMlNDUTBodThrMVlQNko1NkJERHpFZjNraTl2bmtNR2xxV0NLaEhcbjBCQUhkMHYycGplSVBFQy9UVER1YnpSUDNaNCt1YU5DTUVBd0RnWURWUjBQQVFIL0JBUURBZ0trTUE4R0ExVWRcbkV3RUIvd1FGTUFNQkFmOHdIUVlEVlIwT0JCWUVGTzE5dmdGbHVlZ0tVQ2dETE4vN3dlNlRHSHozTUFvR0NDcUdcblNNNDlCQU1DQTBnQU1FVUNJUUNlajg1MTRvQU5rb2l0NmxnM1hOZG1oTUg2a3lOblhBUXd1bkJNcHU4TTFRSWdcbkRHekZlMEk0aUpiVkdLM3RQbDc5S2RHSlM3bVZGMnFSWFBONVI0OTlLTVk9XG4tLS0tLUVORCBDRVJUSUZJQ0FURS0tLS0tIn0sImtpbmQiOiJDb25maWdNYXAiLCJtZXRhZGF0YSI6eyJhbm5vdGF0aW9ucyI6eyJ0cnVzdC5jZXJ0LW1hbmFnZXIuaW8vaGFzaCI6IjBjMDY3OTExZGYwYjdlNjJlMjc0NjZkOTgxNWYwM2VlYTVlODdkMTczMmE3NzVmMDk5NGI2YTA0NmMzZGQwZWQifSwiY3JlYXRpb25UaW1lc3RhbXAiOiIyMDI1LTA4LTA3VDA2OjQ0OjUzWiIsImxhYmVscyI6eyJ0cnVzdC5jZXJ0LW1hbmFnZXIuaW8vYnVuZGxlIjoibGlua2VyZC1pZGVudGl0eS10cnVzdC1yb290cyJ9LCJtYW5hZ2VkRmllbGRzIjpbeyJhcGlWZXJzaW9uIjoidjEiLCJmaWVsZHNUeXBlIjoiRmllbGRzVjEiLCJmaWVsZHNWMSI6eyJmOmRhdGEiOnsiZjpjYS1idW5kbGUuY3J0Ijp7fX0sImY6bWV0YWRhdGEiOnsiZjphbm5vdGF0aW9ucyI6eyJmOnRydXN0LmNlcnQtbWFuYWdlci5pby9oYXNoIjp7fX0sImY6bGFiZWxzIjp7ImY6dHJ1c3QuY2VydC1tYW5hZ2VyLmlvL2J1bmRsZSI6e319LCJmOm93bmVyUmVmZXJlbmNlcyI6eyJrOntcInVpZFwiOlwiYWQ3Y2Y4MTUtYzZhNy00NDMxLTkzNGQtYTAwM2EwNjk5ODAxXCJ9Ijp7fX19fSwibWFuYWdlciI6InRydXN0LW1hbmFnZXIiLCJvcGVyYXRpb24iOiJBcHBseSIsInRpbWUiOiIyMDI1LTA4LTA4VDA0OjA2OjQwWiJ9XSwibmFtZSI6ImxpbmtlcmQtaWRlbnRpdHktdHJ1c3Qtcm9vdHMiLCJuYW1lc3BhY2UiOiJsaW5rZXJkIiwib3duZXJSZWZlcmVuY2VzIjpbeyJhcGlWZXJzaW9uIjoidHJ1c3QuY2VydC1tYW5hZ2VyLmlvL3YxYWxwaGExIiwiYmxvY2tPd25lckRlbGV0aW9uIjp0cnVlLCJjb250cm9sbGVyIjp0cnVlLCJraW5kIjoiQnVuZGxlIiwibmFtZSI6ImxpbmtlcmQtaWRlbnRpdHktdHJ1c3Qtcm9vdHMiLCJ1aWQiOiJhZDdjZjgxNS1jNmE3LTQ0MzEtOTM0ZC1hMDAzYTA2OTk4MDEifV0sInJlc291cmNlVmVyc2lvbiI6Ijg3MzAwMTAyIiwidWlkIjoiNTU1NzVmZWEtMzA4Yy00ZjM4LTg0MjUtYzYzMWY1YmU2YzAzIn19Ci0tLQ==
status:
  phase: WaitingForDelivery`

		u, err := deployer.GetUnstructured([]byte(eventReportYAML), logger)
		Expect(err).To(BeNil())
		Expect(len(u)).To(Equal(1))

		eventReport := &libsveltosv1beta1.EventReport{}
		err = runtime.DefaultUnstructuredConverter.
			FromUnstructured(u[0].UnstructuredContent(), eventReport)
		Expect(err).To(BeNil())

		resources, err := controllers.GetResources(eventReport, logger)
		Expect(err).To(BeNil())
		Expect(len(resources)).To(Equal(1))
	})

	It("removeStaleEventReports removes all EventReports for a given cluster/eventSource pair", func() {
		eventSourceName := randomString()
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeCapi

		eventReport1 := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: clusterNamespace,
				Name:      randomString(),
				Labels:    libsveltosv1beta1.GetEventReportLabels(eventSourceName, clusterName, &clusterType),
			},
		}

		eventReport2 := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: randomString(),
				Name:      randomString(),
				Labels:    libsveltosv1beta1.GetEventReportLabels(eventSourceName, clusterName, &clusterType),
			},
		}

		eventReport3 := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: randomString(),
				Name:      randomString(),
				Labels:    libsveltosv1beta1.GetEventReportLabels(eventSourceName, randomString(), &clusterType),
			},
		}

		wrongClusterType := libsveltosv1beta1.ClusterTypeSveltos
		eventReport4 := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: randomString(),
				Name:      randomString(),
				Labels:    libsveltosv1beta1.GetEventReportLabels(eventSourceName, clusterName, &wrongClusterType),
			},
		}

		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: eventReport1.Namespace,
			},
		}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), eventReport1)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, eventReport1)).To(Succeed())

		ns.Name = eventReport2.Namespace
		ns.SetResourceVersion("")
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), eventReport2)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, eventReport2)).To(Succeed())

		ns.Name = eventReport3.Namespace
		ns.SetResourceVersion("")
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), eventReport3)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, eventReport3)).To(Succeed())

		ns.Name = eventReport4.Namespace
		ns.SetResourceVersion("")
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), eventReport4)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, eventReport4)).To(Succeed())

		Expect(controllers.RemoveStaleEventReports(context.TODO(), testEnv.Client,
			clusterNamespace, clusterName, eventSourceName, clusterType, logger)).To(Succeed())

		currentEventReport := &libsveltosv1beta1.EventReport{}

		// EventReport1 was coming from this cluster/eventSource => expect it to be gone
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: eventReport1.Namespace, Name: eventReport1.Name}, currentEventReport)
			return apierrors.IsNotFound(err)
		}, timeout, pollingInterval).Should(BeTrue())

		// EventReport2 was coming from different cluster/eventSource (wrong namespace) => expect it to be still present
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: eventReport2.Namespace, Name: eventReport2.Name}, currentEventReport)
			return err == nil
		}, timeout, pollingInterval).Should(BeTrue())

		// EventReport3 was coming from different cluster/eventSource (wrong cluster name) => expect it to be still present
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: eventReport3.Namespace, Name: eventReport3.Name}, currentEventReport)
			return err == nil
		}, timeout, pollingInterval).Should(BeTrue())

		// EventReport4 was coming from different cluster/eventSource (wrong clusterType) => expect it to be still present
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: eventReport4.Namespace, Name: eventReport4.Name}, currentEventReport)
			return err == nil
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("removeStaleEventSources removes stale eventSources from managed cluster", func() {
		eventSource := &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.EventSourceSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Kind:    randomString(),
						Group:   randomString(),
						Version: randomString(),
					},
				},
			},
		}

		Expect(testEnv.Create(context.TODO(), eventSource)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, eventSource)).To(Succeed())

		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeCapi

		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: clusterNamespace,
			},
		}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: clusterNamespace,
				Name:      clusterName,
			},
		}
		Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())

		resource := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: v1beta1.EventTriggerSpec{
				EventSourceName: eventSource.Name,
			},
			Status: v1beta1.EventTriggerStatus{
				MatchingClusterRefs: []corev1.ObjectReference{
					{
						Kind: ClusterKind, APIVersion: clusterv1.GroupVersion.String(), Namespace: clusterNamespace, Name: clusterName,
					},
				},
				ClusterInfo: []libsveltosv1beta1.ClusterInfo{},
			},
		}

		Expect(testEnv.Create(context.TODO(), resource)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, resource)).To(Succeed())

		Expect(addTypeInformationToObject(scheme, resource)).To(Succeed())

		// Add EventTrigger as owner of EventSource. This indicates previously EventSource was
		// deployed because of this EventTrigger instance
		k8s_utils.AddOwnerReference(eventSource, resource)
		Expect(testEnv.Update(context.TODO(), eventSource)).To(Succeed())

		// Wait for cache to sync
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(), types.NamespacedName{Name: eventSource.Name}, eventSource)
			if err != nil {
				return false
			}

			targetGK := schema.GroupKind{
				Group: v1beta1.GroupVersion.Group,
				Kind:  v1beta1.EventTriggerKind,
			}

			return util.IsOwnedByObject(eventSource, resource, targetGK)
		}, timeout, pollingInterval).Should(BeTrue())

		createSecretWithKubeconfig(clusterNamespace, clusterName)

		// Test created EventSource instance and added EventTrigger as ownerReference, indicating EventSource was deployed
		// because of the EventTrigger instance.
		// Test has EventTrigger instance reference this EventSource instance.
		// RemoveStaleEventSources will not remove the EventSource test created.
		Expect(controllers.RemoveStaleEventSources(context.TODO(), testEnv.Client, clusterNamespace, clusterName, clusterType,
			resource, false, logger)).To(Succeed())

		Consistently(func() bool {
			currentEventSource := &libsveltosv1beta1.EventSource{}
			err := testEnv.Get(context.TODO(), types.NamespacedName{Name: eventSource.Name}, currentEventSource)
			return err == nil
		}, timeout, pollingInterval).Should(BeTrue())

		currentResource := &v1beta1.EventTrigger{}
		Expect(testEnv.Get(context.TODO(), types.NamespacedName{Name: resource.Name}, currentResource)).To(Succeed())
		currentResource.Spec.EventSourceName = randomString()
		Expect(testEnv.Update(context.TODO(), currentResource)).To(Succeed())

		// Wait for cache to sync
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(), types.NamespacedName{Name: resource.Name}, currentResource)
			return err == nil && currentResource.Spec.EventSourceName != eventSource.Name
		}, timeout, pollingInterval).Should(BeTrue())

		// Test created EventSource instance and added EventTrigger as ownerReference, indicating EventSource was deployed
		// because of the EventTrigger instance.
		// Test has EventTrigger instance reference a different EventSource.
		// RemoveStaleEventSources will remove the EventSource test created.
		Expect(controllers.RemoveStaleEventSources(context.TODO(), testEnv.Client, clusterNamespace, clusterName, clusterType,
			currentResource, false, logger)).To(Succeed())

		Eventually(func() bool {
			currentEventSource := &libsveltosv1beta1.EventSource{}
			err := testEnv.Get(context.TODO(), types.NamespacedName{Name: eventSource.Name}, currentEventSource)
			if err != nil {
				return apierrors.IsNotFound(err)
			}
			return false
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("deployEventSource deploys referenced EventSource in the managed cluster", func() {
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeCapi
		labelKey := randomString()
		labelValue := labelProduction

		eventSourceNamePrefix := "eventsource"
		eventSource := &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("%s-%s-%s", eventSourceNamePrefix, clusterName, labelValue),
			},
			Spec: libsveltosv1beta1.EventSourceSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Kind:    randomString(),
						Group:   randomString(),
						Version: randomString(),
					},
				},
			},
		}

		Expect(testEnv.Create(context.TODO(), eventSource)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, eventSource)).To(Succeed())

		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: clusterNamespace,
			},
		}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: clusterNamespace,
				Name:      clusterName,
				Labels: map[string]string{
					labelKey: labelValue,
				},
			},
		}
		Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())

		resource := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: v1beta1.EventTriggerSpec{
				EventSourceName: fmt.Sprintf("%s-{{ .Cluster.metadata.name }}-{{ index .Cluster.metadata.labels %q}}",
					eventSourceNamePrefix, labelKey),
			},
			Status: v1beta1.EventTriggerStatus{
				MatchingClusterRefs: []corev1.ObjectReference{
					{
						Kind: ClusterKind, APIVersion: clusterv1.GroupVersion.String(), Namespace: clusterNamespace, Name: clusterName,
					},
				},
				ClusterInfo: []libsveltosv1beta1.ClusterInfo{},
			},
		}

		Expect(testEnv.Create(context.TODO(), resource)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, resource)).To(Succeed())

		Expect(addTypeInformationToObject(scheme, resource)).To(Succeed())

		createSecretWithKubeconfig(clusterNamespace, clusterName)

		// DeployEventSource creates referenced EventSource in the managed cluster.
		// We are using testEnv as both management cluster (where this test has already created EventSource)
		// and managed cluster (where EventSource is supposed to be created).
		// Existence of EventSource does not verify DeployEventSource. But DeployEventSource is also supposed
		// to add EventTrigger as OwnerReference of EventSource and annotation. So test verifies that.
		Expect(controllers.DeployEventSource(context.TODO(), testEnv.Client, clusterNamespace, clusterName,
			clusterType, resource, deployer.Options{}, logger)).To(Succeed())

		Eventually(func() bool {
			instantiatedEventSourceName := fmt.Sprintf("%s-%s-%s", eventSourceNamePrefix, cluster.Name, labelValue)

			currentEventSource := &libsveltosv1beta1.EventSource{}
			err := testEnv.Get(context.TODO(), types.NamespacedName{Name: instantiatedEventSourceName}, currentEventSource)
			if err != nil {
				return false
			}

			targetGK := schema.GroupKind{
				Group: v1beta1.GroupVersion.Group,
				Kind:  v1beta1.EventTriggerKind,
			}

			if !util.IsOwnedByObject(currentEventSource, resource, targetGK) {
				return false
			}
			if currentEventSource.Annotations == nil {
				return false
			}
			if _, ok := currentEventSource.Annotations[libsveltosv1beta1.DeployedBySveltosAnnotation]; !ok {
				return false
			}
			return true
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("processEventTriggerForCluster deploys referenced EventSource and remove stale EventSources", func() {
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeCapi

		// Create a Cluster (of type CAPI)
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: clusterNamespace,
			},
		}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: clusterNamespace,
				Name:      clusterName,
			},
		}
		Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())
		Expect(addTypeInformationToObject(testEnv.GetScheme(), cluster)).To(Succeed())

		createSecretWithKubeconfig(clusterNamespace, clusterName)

		currentEventSourceName := randomString()
		staleEventSourceName := randomString()

		// Create an EventTrigger referencing above EventSource
		resource := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: v1beta1.EventTriggerSpec{
				EventSourceName: currentEventSourceName,
			},
			Status: v1beta1.EventTriggerStatus{
				MatchingClusterRefs: []corev1.ObjectReference{
					{
						Kind: ClusterKind, APIVersion: clusterv1.GroupVersion.String(),
						Namespace: clusterNamespace,
						Name:      clusterName,
					},
				},
				ClusterInfo: []libsveltosv1beta1.ClusterInfo{},
			},
		}

		Expect(testEnv.Create(context.TODO(), resource)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, resource)).To(Succeed())
		Expect(addTypeInformationToObject(scheme, resource)).To(Succeed())

		// Create a stale EventSource
		staleEventSource := &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: staleEventSourceName,
			},
			Spec: libsveltosv1beta1.EventSourceSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Kind:    randomString(),
						Group:   randomString(),
						Version: randomString(),
					},
				},
			},
		}
		Expect(testEnv.Create(context.TODO(), staleEventSource)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, staleEventSource)).To(Succeed())

		// Add EventTrigger as OwnerReference of the staleEventSource
		k8s_utils.AddOwnerReference(staleEventSource, resource)
		Expect(testEnv.Update(context.TODO(), staleEventSource)).To(Succeed())

		eventSource := &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: currentEventSourceName,
			},
			Spec: libsveltosv1beta1.EventSourceSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Kind:    randomString(),
						Group:   randomString(),
						Version: randomString(),
					},
				},
			},
		}
		Expect(testEnv.Create(context.TODO(), eventSource)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, eventSource)).To(Succeed())

		// Test created staleEventSource pretending it was created by EventTrigger instance (set as OwnerReference)
		// Test created eventSource
		// EventTrigger is now referencing eventSource, so ProcessEventTriggerForCluster will:
		// - remove staleEventSource
		// - add EventTrigger as OwnerReference for eventSource
		Expect(controllers.ProcessEventTriggerForCluster(context.TODO(), testEnv.Client, clusterNamespace, clusterName,
			resource.Name, v1beta1.FeatureEventTrigger, clusterType, deployer.Options{}, logger)).To(Succeed())

		currentEventSource := &libsveltosv1beta1.EventSource{}
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(), types.NamespacedName{Name: currentEventSourceName}, currentEventSource)
			if err != nil {
				return false
			}

			targetGK := schema.GroupKind{
				Group: v1beta1.GroupVersion.Group,
				Kind:  v1beta1.EventTriggerKind,
			}

			return util.IsOwnedByObject(currentEventSource, resource, targetGK)
		}, timeout, pollingInterval).Should(BeTrue())

		Eventually(func() bool {
			err := testEnv.Get(context.TODO(), types.NamespacedName{Name: staleEventSourceName}, currentEventSource)
			return err != nil && apierrors.IsNotFound(err)
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("instantiateOneClusterProfilePerAllResource creates clusterProfile for all resource", func() {
		nginxName := nginxDeploymentName
		nginxNamespace := randomString()

		u, err := k8s_utils.GetUnstructured([]byte(fmt.Sprintf(nginxDepl, nginxName, nginxNamespace)))
		Expect(err).To(BeNil())

		collectedResources := []unstructured.Unstructured{*u}
		result := ""
		for i := range collectedResources {
			r := &collectedResources[i]
			tmpJson, jsonErr := r.MarshalJSON()
			Expect(jsonErr).To(BeNil())

			result += string(tmpJson)
			result += separator
		}

		eventSourceName := randomString()
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeCapi

		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: randomString(),
				Name:      randomString(),
				Labels:    libsveltosv1beta1.GetEventReportLabels(eventSourceName, clusterName, &clusterType),
			},
			Spec: libsveltosv1beta1.EventReportSpec{
				MatchingResources: []corev1.ObjectReference{
					{Kind: deploymentKind, APIVersion: corev1.SchemeGroupVersion.String(),
						Namespace: nginxNamespace, Name: nginxName},
				},
				Resources:        []byte(result),
				ClusterNamespace: clusterNamespace,
				ClusterName:      clusterName,
				ClusterType:      clusterType,
				EventSourceName:  eventSourceName,
			},
		}

		eventTrigger := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{Name: randomString()},
			Spec: v1beta1.EventTriggerSpec{
				EventSourceName: eventSourceName,
				HelmCharts: []configv1beta1.HelmChart{
					{
						RepositoryURL:    randomString(),
						ReleaseNamespace: "{{  (index .MatchingResources 0).Namespace }}",
						ReleaseName:      randomString(),
						ChartName:        randomString(),
						ChartVersion:     randomString(),
					},
				},
			},
		}

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: clusterNamespace},
		}

		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: clusterNamespace,
			},
		}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())

		_, err = controllers.InstantiateOneClusterProfilePerAllResource(context.TODO(), testEnv.Client,
			clusterNamespace, clusterName, clusterType, eventTrigger, eventReport, logger)
		Expect(err).To(BeNil())

		labels := controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName, eventTrigger.Name,
			eventReport, clusterType)

		listOptions := []client.ListOption{
			client.MatchingLabels(labels),
		}

		Eventually(func() bool {
			clusterProfiles := &configv1beta1.ClusterProfileList{}
			err := testEnv.List(context.TODO(), clusterProfiles, listOptions...)
			if err != nil {
				return false
			}
			return len(clusterProfiles.Items) == 1
		}, timeout, pollingInterval).Should(BeTrue())

		clusterProfiles := &configv1beta1.ClusterProfileList{}
		Expect(testEnv.List(context.TODO(), clusterProfiles, listOptions...)).To(Succeed())
		Expect(len(clusterProfiles.Items)).To(Equal(1))
		Expect(clusterProfiles.Items[0].Spec.ClusterRefs).ToNot(BeNil())
		Expect(len(clusterProfiles.Items[0].Spec.ClusterRefs)).To(Equal(1))
		Expect(clusterProfiles.Items[0].Spec.ClusterRefs[0].Namespace).To(Equal(clusterNamespace))
		Expect(clusterProfiles.Items[0].Spec.ClusterRefs[0].Name).To(Equal(clusterName))
		Expect(clusterProfiles.Items[0].Spec.ClusterRefs[0].Kind).To(Equal(ClusterKind))
		Expect(len(clusterProfiles.Items[0].Spec.HelmCharts)).To(Equal(1))
	})

	It("instantiateOneClusterProfilePerResource creates one ClusterProfile for resource", func() {
		nginxName := nginxDeploymentName
		nginxNamespace1 := randomString()
		nginxNamespace2 := randomString()

		u1, err := k8s_utils.GetUnstructured([]byte(fmt.Sprintf(nginxDepl, nginxName, nginxNamespace1)))
		Expect(err).To(BeNil())

		var u2 *unstructured.Unstructured
		u2, err = k8s_utils.GetUnstructured([]byte(fmt.Sprintf(nginxDepl, nginxName, nginxNamespace2)))
		Expect(err).To(BeNil())

		collectedResources := []unstructured.Unstructured{*u1, *u2}
		result := ""
		for i := range collectedResources {
			r := &collectedResources[i]
			tmpJson, jsonErr := r.MarshalJSON()
			Expect(jsonErr).To(BeNil())

			result += string(tmpJson)
			result += separator
		}

		eventSourceName := randomString()
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeCapi

		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: randomString(),
				Name:      randomString(),
				Labels:    libsveltosv1beta1.GetEventReportLabels(eventSourceName, clusterName, &clusterType),
			},
			Spec: libsveltosv1beta1.EventReportSpec{
				MatchingResources: []corev1.ObjectReference{
					{Kind: deploymentKind, APIVersion: corev1.SchemeGroupVersion.String(),
						Namespace: nginxNamespace1, Name: nginxName},
					{Kind: deploymentKind, APIVersion: corev1.SchemeGroupVersion.String(),
						Namespace: nginxNamespace2, Name: nginxName},
				},
				Resources:        []byte(result),
				ClusterNamespace: clusterNamespace,
				ClusterName:      clusterName,
				ClusterType:      clusterType,
				EventSourceName:  eventSourceName,
			},
		}

		eventTrigger := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{Name: randomString()},
			Spec: v1beta1.EventTriggerSpec{
				EventSourceName: eventSourceName,
				HelmCharts: []configv1beta1.HelmChart{
					{
						RepositoryName:   randomString(),
						RepositoryURL:    randomString(),
						ReleaseNamespace: matchingResourceNamespaceTmpl,
						ReleaseName:      randomString(),
						ChartName:        randomString() + "{{ .Cluster.metadata.name }}",
						ChartVersion:     randomString(),
						HelmChartAction:  configv1beta1.HelmChartActionInstall,
					},
				},
				KustomizationRefs: []configv1beta1.KustomizationRef{
					{
						Namespace: matchingResourceNamespaceTmpl,
						Name:      randomString() + "{{ .Cluster.metadata.name }}",
						Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
						Path:      randomString() + "{{ .Cluster.metadata.name }}" + matchingResourceNamespaceTmpl,
					},
				},
			},
		}

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: clusterNamespace},
		}

		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: clusterNamespace,
			},
		}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())

		_, err = controllers.InstantiateOneClusterProfilePerResource(context.TODO(), testEnv.Client,
			clusterNamespace, clusterName, clusterType, eventTrigger, eventReport, logger)
		Expect(err).To(BeNil())

		labels := controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName, eventTrigger.Name,
			eventReport, clusterType)

		listOptions := []client.ListOption{
			client.MatchingLabels(labels),
		}

		Eventually(func() bool {
			clusterProfiles := &configv1beta1.ClusterProfileList{}
			err := testEnv.List(context.TODO(), clusterProfiles, listOptions...)
			if err != nil {
				return false
			}
			return len(clusterProfiles.Items) == 2
		}, timeout, pollingInterval).Should(BeTrue())

		clusterProfiles := &configv1beta1.ClusterProfileList{}
		Expect(testEnv.List(context.TODO(), clusterProfiles, listOptions...)).To(Succeed())
		Expect(len(clusterProfiles.Items)).To(Equal(2))

		for i := 0; i < 2; i++ {
			Expect(clusterProfiles.Items[i].Spec.ClusterRefs).ToNot(BeNil())
			Expect(len(clusterProfiles.Items[i].Spec.ClusterRefs)).To(Equal(1))
			Expect(clusterProfiles.Items[i].Spec.ClusterRefs[0].Namespace).To(Equal(clusterNamespace))
			Expect(clusterProfiles.Items[i].Spec.ClusterRefs[0].Name).To(Equal(clusterName))
			Expect(clusterProfiles.Items[i].Spec.ClusterRefs[0].Kind).To(Equal(ClusterKind))
			Expect(len(clusterProfiles.Items[i].Spec.HelmCharts)).To(Equal(1))
			Expect(len(clusterProfiles.Items[i].Spec.KustomizationRefs)).To(Equal(1))
		}
	})

	It("removeClusterProfiles removes stales clusterProfiles", func() {
		eventTriggerName := randomString()
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeSveltos

		eventSourceName := randomString()
		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: map[string]string{
					libsveltosv1beta1.EventSourceNameLabel: eventSourceName,
				},
			},
		}

		clusterProfile := &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName, eventTriggerName,
					eventReport, clusterType),
			},
		}

		toBeRemovedClusterProfile := &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName, eventTriggerName,
					eventReport, clusterType),
			},
		}

		eventTrigger := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{Name: eventTriggerName},
			Spec: v1beta1.EventTriggerSpec{
				EventSourceName: eventSourceName,
				HelmCharts: []configv1beta1.HelmChart{
					{
						RepositoryName:   randomString(),
						RepositoryURL:    randomString(),
						ReleaseNamespace: matchingResourceNamespaceTmpl,
						ReleaseName:      randomString(),
						ChartName:        randomString(),
						ChartVersion:     randomString(),
						HelmChartAction:  configv1beta1.HelmChartActionInstall,
					},
				},
			},
		}

		initObjects := []client.Object{
			clusterProfile, toBeRemovedClusterProfile, eventTrigger,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		staleFound, err := controllers.RemoveClusterProfiles(context.TODO(), c, clusterNamespace, clusterName, clusterType, eventTrigger,
			eventReport, []*configv1beta1.ClusterProfile{clusterProfile}, logger)
		Expect(err).NotTo(HaveOccurred())
		Expect(staleFound).To(BeTrue())

		clusterProfiles := &configv1beta1.ClusterProfileList{}
		Expect(c.List(context.TODO(), clusterProfiles)).To(Succeed())
		Expect(len(clusterProfiles.Items)).To(Equal(1))
		Expect(clusterProfiles.Items[0].Name).To(Equal(clusterProfile.Name))
	})

	It("getClusterProfileName returns the correct name for a clusterProfile", func() {
		eventTriggerName := randomString()
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeSveltos

		eventSourceName := randomString()
		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: map[string]string{
					libsveltosv1beta1.EventSourceNameLabel: eventSourceName,
				},
			},
		}

		eventTrigger := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{Name: eventTriggerName},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).Build()

		labels := controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName, eventTriggerName,
			eventReport, clusterType)

		name, err := controllers.GetClusterProfileName(context.TODO(), c, clusterNamespace, clusterName,
			eventTrigger, nil, labels, logger)
		Expect(err).To(BeNil())
		Expect(name).ToNot(BeEmpty())

		clusterProfile := &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
				Labels: controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName, eventTriggerName,
					eventReport, clusterType),
			},
		}

		Expect(c.Create(context.TODO(), clusterProfile)).To(Succeed())

		var currentName string
		currentName, err = controllers.GetClusterProfileName(context.TODO(), c, clusterNamespace, clusterName,
			eventTrigger, nil, labels, logger)
		Expect(err).To(BeNil())
		Expect(currentName).To(Equal(name))
	})

	It("getClusterProfileName use InstantiatedProfileNameFormat when defined", func() {
		eventTriggerName := randomString()
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeCapi

		eventSourceName := randomString()

		eventResource := corev1.ObjectReference{Kind: secretKind, APIVersion: corev1.SchemeGroupVersion.String(),
			Namespace: randomString(), Name: randomString()}
		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: map[string]string{
					libsveltosv1beta1.EventSourceNameLabel: eventSourceName,
				},
			},
			Spec: libsveltosv1beta1.EventReportSpec{
				MatchingResources: []corev1.ObjectReference{
					eventResource,
				},
			},
		}

		eventTrigger := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{Name: eventTriggerName},
			Spec: v1beta1.EventTriggerSpec{
				InstantiatedProfileNameFormat: "{{ .Cluster.metadata.namespace }}-{{ .Cluster.metadata.name }}-{{ .MatchingResource.Name }}-my-profile",
				OneForEvent:                   true,
			},
		}

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterName,
				Namespace: clusterNamespace,
			},
		}
		Expect(addTypeInformationToObject(scheme, cluster)).To(Succeed())

		initObjects := []client.Object{
			cluster, eventTrigger, eventReport,
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(initObjects...).Build()

		objects, err := controllers.PrepareCurrentObjectList(ctx, c, clusterNamespace, clusterName, clusterType, eventReport, logger)
		Expect(err).To(BeNil())

		labels := controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName, eventTriggerName,
			eventReport, clusterType)

		name, err := controllers.GetClusterProfileName(context.TODO(), c, clusterNamespace, clusterName,
			eventTrigger, objects[0], labels, logger)
		Expect(err).To(BeNil())
		Expect(name).ToNot(BeEmpty())
		Expect(name).To(Equal(fmt.Sprintf("%s-%s-%s-my-profile", clusterNamespace, clusterName, eventResource.Name)))

		clusterProfile := &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
				Labels: controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName, eventTriggerName,
					eventReport, clusterType),
			},
		}

		Expect(c.Create(context.TODO(), clusterProfile)).To(Succeed())

		var currentName string
		currentName, err = controllers.GetClusterProfileName(context.TODO(), c, clusterNamespace, clusterName,
			eventTrigger, objects[0], labels, logger)
		Expect(err).To(BeNil())
		Expect(currentName).To(Equal(name))
	})

	It("getClusterProfileName accepts an existing ClusterProfile whose name matches the template name", func() {
		eventTriggerName := randomString()
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeCapi

		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: map[string]string{
					libsveltosv1beta1.EventSourceNameLabel: randomString(),
				},
			},
			Spec: libsveltosv1beta1.EventReportSpec{
				MatchingResources: []corev1.ObjectReference{
					{Kind: secretKind, APIVersion: corev1.SchemeGroupVersion.String(),
						Namespace: randomString(), Name: randomString()},
				},
			},
		}

		// The name this format renders to is the name used to look for an already existing ClusterProfile
		eventTrigger := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{Name: eventTriggerName},
			Spec: v1beta1.EventTriggerSpec{
				InstantiatedProfileNameFormat: "{{ .Cluster.metadata.namespace }}-{{ .Cluster.metadata.name }}-" + eventTriggerName,
			},
		}

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: clusterNamespace},
		}
		Expect(addTypeInformationToObject(scheme, cluster)).To(Succeed())

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, eventTrigger, eventReport).Build()

		objects, err := controllers.PrepareCurrentObjectList(ctx, c, clusterNamespace, clusterName, clusterType,
			eventReport, logger)
		Expect(err).To(BeNil())

		// Labels as set on the ClusterProfile created by event-manager. A tenant admin adds its own.
		labels := controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName, eventTriggerName,
			eventReport, clusterType)
		labels = controllers.AppendServiceAccountLabels(&v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					libsveltosv1beta1.ServiceAccountNamespaceLabel: randomString(),
					libsveltosv1beta1.ServiceAccountNameLabel:      randomString(),
				},
			},
		}, labels)

		name, err := controllers.GetClusterProfileName(context.TODO(), c, clusterNamespace, clusterName,
			eventTrigger, objects[0], labels, logger)
		Expect(err).To(BeNil())
		Expect(name).To(Equal(fmt.Sprintf("%s-%s-%s", clusterNamespace, clusterName, eventTriggerName)))

		clusterProfile := &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		}
		Expect(c.Create(context.TODO(), clusterProfile)).To(Succeed())

		// The ClusterProfile created by this very EventTrigger exists now: it must be recognized as owned
		name, err = controllers.GetClusterProfileName(context.TODO(), c, clusterNamespace, clusterName,
			eventTrigger, objects[0], labels, logger)
		Expect(err).To(BeNil())
		Expect(name).To(Equal(clusterProfile.Name))
	})

	It("getClusterProfileName fails when the existing ClusterProfile with the template name is owned by another EventTrigger", func() {
		eventTriggerName := randomString()
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeCapi

		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: map[string]string{
					libsveltosv1beta1.EventSourceNameLabel: randomString(),
				},
			},
			Spec: libsveltosv1beta1.EventReportSpec{
				MatchingResources: []corev1.ObjectReference{
					{Kind: secretKind, APIVersion: corev1.SchemeGroupVersion.String(),
						Namespace: randomString(), Name: randomString()},
				},
			},
		}

		eventTrigger := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{Name: eventTriggerName},
			Spec: v1beta1.EventTriggerSpec{
				InstantiatedProfileNameFormat: "{{ .Cluster.metadata.namespace }}-{{ .Cluster.metadata.name }}-" + eventTriggerName,
			},
		}

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: clusterNamespace},
		}
		Expect(addTypeInformationToObject(scheme, cluster)).To(Succeed())

		// Same name as the one the format renders to, but not created by this EventTrigger
		clusterProfile := &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("%s-%s-%s", clusterNamespace, clusterName, eventTriggerName),
				Labels: map[string]string{
					"eventtrigger.lib.projectsveltos.io/eventtriggername": randomString(),
				},
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(cluster, eventTrigger, eventReport, clusterProfile).Build()

		objects, err := controllers.PrepareCurrentObjectList(ctx, c, clusterNamespace, clusterName, clusterType,
			eventReport, logger)
		Expect(err).To(BeNil())

		labels := controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName, eventTriggerName,
			eventReport, clusterType)

		_, err = controllers.GetClusterProfileName(context.TODO(), c, clusterNamespace, clusterName,
			eventTrigger, objects[0], labels, logger)
		Expect(err).ToNot(BeNil())
	})

	It("instantiateReferencedPolicies instantiates referenced configMap/secret", func() {
		eventTriggerName := randomString()

		namespace := randomString()

		configMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      randomString(),
				// Mark resource as template so instantiateReferencedPolicies
				// will generate a new one in projectsveltos namespace
				Annotations: map[string]string{
					v1beta1.InstantiateAnnotation: labelValueOk,
				},
			},
			Data: map[string]string{
				policyKey: randomString(),
			},
		}

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      randomString(),
				// Mark resource as template so instantiateReferencedPolicies
				// will generate a new one in projectsveltos namespace
				Annotations: map[string]string{
					v1beta1.InstantiateAnnotation: labelValueOk,
				},
			},
			Type: libsveltosv1beta1.ClusterProfileSecretType,
			Data: map[string][]byte{
				policyKey: []byte(randomString()),
			},
		}

		eventSourceName := randomString()
		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: map[string]string{
					libsveltosv1beta1.EventSourceNameLabel: eventSourceName,
				},
			},
		}

		eventTrigger := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{Name: eventTriggerName},
			Spec: v1beta1.EventTriggerSpec{
				EventSourceName: eventSourceName,
				PolicyRefs: []configv1beta1.PolicyRef{
					{
						DeploymentType: configv1beta1.DeploymentTypeLocal,
						Kind:           string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
						Name:           configMap.Name,
						Namespace:      configMap.Namespace,
					},
					{
						DeploymentType: configv1beta1.DeploymentTypeRemote,
						Kind:           string(libsveltosv1beta1.SecretReferencedResourceKind),
						Name:           secret.Name,
						Namespace:      secret.Namespace,
					},
				},
			},
		}

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: namespace,
			},
		}
		Expect(addTypeInformationToObject(scheme, cluster)).To(Succeed())

		clusterRef := &corev1.ObjectReference{
			Namespace:  namespace,
			Name:       cluster.Name,
			Kind:       ClusterKind,
			APIVersion: clusterv1.GroupVersion.String(),
		}

		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), secret)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, secret)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), configMap)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, configMap)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), eventTrigger)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, eventTrigger)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())

		object := &controllers.CurrentObject{
			MatchingResource: corev1.ObjectReference{
				Kind:       "Service",
				APIVersion: coreV1APIVersion,
				Namespace:  randomString(),
				Name:       randomString(),
			},
		}

		labels := controllers.GetInstantiatedObjectLabels(clusterRef.Namespace, clusterRef.Name, eventTrigger.Name,
			eventReport, libsveltosv1beta1.ClusterTypeCapi)

		localSet, remoteSet, err := controllers.InstantiateReferencedPolicyRefs(context.TODO(), testEnv.Client,
			eventTrigger, randomString(), eventTrigger, clusterRef, object, labels, logger)
		Expect(err).To(BeNil())
		Expect(localSet).ToNot(BeNil())
		Expect(len(localSet)).To(Equal(1))
		Expect(remoteSet).ToNot(BeNil())
		Expect(len(remoteSet)).To(Equal(1))

		expectedLabels := controllers.GetInstantiatedObjectLabels(clusterRef.Namespace, clusterRef.Name, eventTrigger.Name,
			eventReport, libsveltosv1beta1.ClusterTypeCapi)

		listOptions := []client.ListOption{
			client.InNamespace(sveltosNamespace),
			client.MatchingLabels(expectedLabels),
		}

		Eventually(func() bool {
			configMaps := &corev1.ConfigMapList{}
			err := testEnv.List(context.TODO(), configMaps, listOptions...)
			if err != nil {
				return false
			}

			return len(configMaps.Items) == 1
		}, timeout, pollingInterval).Should(BeTrue())

		Eventually(func() bool {
			secrets := &corev1.SecretList{}
			err := testEnv.List(context.TODO(), secrets, listOptions...)
			if err != nil {
				return false
			}

			return len(secrets.Items) == 1
		}, timeout, pollingInterval).Should(BeTrue())

		configMaps := &corev1.ConfigMapList{}
		Expect(testEnv.List(context.TODO(), configMaps, listOptions...)).To(Succeed())
		Expect(len(configMaps.Items)).To(Equal(1))
		validateLabels(configMaps.Items[0].Labels, clusterRef, eventTriggerName, configMap)
		Expect(reflect.DeepEqual(configMaps.Items[0].Data, configMap.Data)).To(BeTrue())

		secrets := &corev1.SecretList{}
		Expect(testEnv.List(context.TODO(), secrets, listOptions...)).To(Succeed())
		Expect(len(secrets.Items)).To(Equal(1))
		validateLabels(secrets.Items[0].Labels, clusterRef, eventTriggerName, secret)
		Expect(reflect.DeepEqual(secrets.Items[0].Data, secret.Data)).To(BeTrue())
	})

	It("instantiateReferencedPolicies, one for all resources, instantiates referenced configMap", func() {
		eventTriggerName := randomString()

		namespace := randomString()

		ingress := `apiVersion: networking.k8s.io/v1
    kind: Ingress
    metadata:
      name: ingress
      namespace: %s
      annotations:
        nginx.ingress.kubernetes.io/rewrite-target: /
    spec:
      ingressClassName: http-ingress
      rules:
        - http:
            paths:
            {{ range .Resources }}
            - path: /{{ .metadata.name }}
              pathType: Prefix
              backend:
                service:
                  name: {{ .metadata.name }}
                  port:
                    {{ range .spec.ports }}
                    {{if or (eq (int .port) 443) (eq (int .port) 8443) }}
                    number: {{ .port }}
                    {{ end }}
                    {{ end }}
            {{ end }}`

		configMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      randomString(),
				// Mark resource as template so instantiateReferencedPolicies
				// will generate a new one in projectsveltos namespace
				Annotations: map[string]string{
					v1beta1.InstantiateAnnotation: labelValueOk,
				},
			},
			Data: map[string]string{
				policyKey: fmt.Sprintf(ingress, namespace),
			},
		}

		eventTrigger := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{Name: eventTriggerName},
			Spec: v1beta1.EventTriggerSpec{
				EventSourceName: randomString(),
				OneForEvent:     false,
				PolicyRefs: []configv1beta1.PolicyRef{
					{
						DeploymentType: configv1beta1.DeploymentTypeRemote,
						Kind:           string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
						Name:           configMap.Name,
						Namespace:      configMap.Namespace,
					},
				},
			},
		}

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: namespace,
			},
		}
		Expect(addTypeInformationToObject(scheme, cluster)).To(Succeed())

		clusterRef := &corev1.ObjectReference{
			Namespace:  namespace,
			Name:       cluster.Name,
			Kind:       ClusterKind,
			APIVersion: clusterv1.GroupVersion.String(),
		}

		eventSourceName := randomString()
		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: namespace,
				Labels: map[string]string{
					libsveltosv1beta1.EventSourceNameLabel: eventSourceName,
				},
			},
		}

		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: configMap.Namespace,
			},
		}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv, ns)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), configMap)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv, configMap)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), eventReport)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv, eventReport)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), eventTrigger)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv, eventTrigger)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv, cluster)).To(Succeed())

		httpsService1 := `apiVersion: v1
kind: Service
metadata:
  name: my-service-1
spec:
  selector:
    app.kubernetes.io/name: MyApp
  ports:
    - name: http
      protocol: TCP
      port: 80
      targetPort: 9376
    - name: https
      protocol: TCP
      port: 443
      targetPort: 9377`

		httpsService2 := `apiVersion: v1
kind: Service
metadata:
  name: my-service-2
spec:
  selector:
    app.kubernetes.io/name: MyApp
  ports:
    - name: http
      protocol: TCP
      port: 80
      targetPort: 9378
    - name: https
      protocol: TCP
      port: 8443
      targetPort: 9379`

		u1, err := k8s_utils.GetUnstructured([]byte(httpsService1))
		Expect(err).To(BeNil())

		var u2 *unstructured.Unstructured
		u2, err = k8s_utils.GetUnstructured([]byte(httpsService2))
		Expect(err).To(BeNil())

		objects := &controllers.CurrentObjects{
			Resources: []map[string]interface{}{
				u1.UnstructuredContent(),
				u2.UnstructuredContent(),
			},
		}

		labels := controllers.GetInstantiatedObjectLabels(clusterRef.Namespace, clusterRef.Name, eventTrigger.Name,
			eventReport, libsveltosv1beta1.ClusterTypeCapi)

		localSet, remoteSet, err := controllers.InstantiateReferencedPolicyRefs(context.TODO(), testEnv,
			eventTrigger, randomString(), eventTrigger, clusterRef, objects, labels, logger)
		Expect(err).To(BeNil())
		Expect(localSet).ToNot(BeNil())
		Expect(len(localSet)).To(Equal(0))
		Expect(remoteSet).ToNot(BeNil())
		Expect(len(remoteSet)).To(Equal(1))

		listOptions := []client.ListOption{
			client.InNamespace(sveltosNamespace),
			client.MatchingLabels(labels),
		}

		Eventually(func() bool {
			configMaps := &corev1.ConfigMapList{}
			err := testEnv.List(context.TODO(), configMaps, listOptions...)
			if err != nil {
				return false
			}
			return len(configMaps.Items) == 1
		}, timeout, pollingInterval).Should(BeTrue())

		configMaps := &corev1.ConfigMapList{}
		Expect(testEnv.List(context.TODO(), configMaps, listOptions...)).To(Succeed())
		Expect(len(configMaps.Items)).To(Equal(1))
		Expect(configMaps.Items[0].Data).ToNot(BeEmpty())
		Expect(configMaps.Items[0].Data[policyKey]).To(ContainSubstring("443"))
		Expect(configMaps.Items[0].Data[policyKey]).To(ContainSubstring("8443"))
	})

	It("removeConfigMaps removes stale ConfigMaps", func() {
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeCapi
		eventTriggerName := randomString()

		eventSourceName := randomString()
		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: map[string]string{
					libsveltosv1beta1.EventSourceNameLabel: eventSourceName,
				},
			},
		}

		configMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: sveltosNamespace,
				Name:      randomString(),
				Labels: controllers.GetInstantiatedObjectLabels(clusterNamespace,
					clusterName, eventTriggerName, eventReport, clusterType),
			},
			Data: map[string]string{
				randomString(): randomString(),
			},
		}

		toBeRemovedConfigMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: sveltosNamespace,
				Name:      randomString(),
				Labels: controllers.GetInstantiatedObjectLabels(clusterNamespace,
					clusterName, eventTriggerName, eventReport, clusterType),
			},
			Data: map[string]string{
				randomString(): randomString(),
			},
		}

		initObjects := []client.Object{
			configMap, toBeRemovedConfigMap,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		eventTrigger := v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{
				Name: eventTriggerName,
			},
		}
		policyRef := libsveltosv1beta1.PolicyRef{
			Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			Namespace: configMap.Namespace,
			Name:      configMap.Name,
		}
		policyRefs := map[libsveltosv1beta1.PolicyRef]bool{policyRef: true}

		Expect(controllers.RemoveConfigMaps(context.TODO(), c, clusterNamespace, clusterName, clusterType,
			&eventTrigger, eventReport, policyRefs, logger)).To(Succeed())

		listOptions := []client.ListOption{
			client.InNamespace(sveltosNamespace),
		}
		configMapList := &corev1.ConfigMapList{}
		Expect(c.List(context.TODO(), configMapList, listOptions...)).To(Succeed())
		Expect(len(configMapList.Items)).To(Equal(1))
		Expect(configMapList.Items[0].Name).To(Equal(configMap.Name))
	})

	It("removeSecrets removes stale Secrets", func() {
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeCapi
		eventTriggerName := randomString()

		eventSourceName := randomString()
		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: map[string]string{
					libsveltosv1beta1.EventSourceNameLabel: eventSourceName,
				},
			},
		}

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: sveltosNamespace,
				Name:      randomString(),
				Labels: controllers.GetInstantiatedObjectLabels(clusterNamespace,
					clusterName, eventTriggerName, eventReport, clusterType),
			},
			Type: libsveltosv1beta1.ClusterProfileSecretType,
			Data: map[string][]byte{
				randomString(): []byte(randomString()),
			},
		}

		toBeRemovedSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: sveltosNamespace,
				Name:      randomString(),
				Labels: controllers.GetInstantiatedObjectLabels(clusterNamespace,
					clusterName, eventTriggerName, eventReport, clusterType),
			},
			Type: libsveltosv1beta1.ClusterProfileSecretType,
			Data: map[string][]byte{
				randomString(): []byte(randomString()),
			},
		}

		initObjects := []client.Object{
			secret, toBeRemovedSecret,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		eventTrigger := v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{
				Name: eventTriggerName,
			},
		}
		policyRef := libsveltosv1beta1.PolicyRef{
			Kind:      string(libsveltosv1beta1.SecretReferencedResourceKind),
			Namespace: secret.Namespace,
			Name:      secret.Name,
		}
		policyRefs := map[libsveltosv1beta1.PolicyRef]bool{policyRef: true}

		Expect(controllers.RemoveSecrets(context.TODO(), c, clusterNamespace, clusterName, clusterType,
			&eventTrigger, eventReport, policyRefs, logger)).To(Succeed())

		listOptions := []client.ListOption{
			client.InNamespace(sveltosNamespace),
		}
		secretList := &corev1.SecretList{}
		Expect(c.List(context.TODO(), secretList, listOptions...)).To(Succeed())
		Expect(len(secretList.Items)).To(Equal(1))
		Expect(secretList.Items[0].Name).To(Equal(secret.Name))
	})

	It("instantiateDataSection properly instantiate Data section", func() {
		content := map[string]string{
			"calico": networkPolicy,
		}

		service := `apiVersion: v1
kind: Service
metadata:
  name: my-service
  namespace: front-end
spec:
  selector:
    app.kubernetes.io/name: myApp
  ports:
    - protocol: TCP
      port: 80
      targetPort: 9376`

		u, err := k8s_utils.GetUnstructured([]byte(service))
		Expect(err).To(BeNil())
		Expect(u).ToNot(BeNil())

		object := controllers.CurrentObject{
			Resource: u.UnstructuredContent(),
		}

		var instantiatedContent map[string]string
		instantiatedContent, err = controllers.InstantiateDataSection(randomString(), content, object, false, logger)
		Expect(err).To(BeNil())
		Expect(instantiatedContent).ToNot(BeEmpty())

		configMap := corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: randomString(),
			},
			Data: instantiatedContent,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		Expect(c.Create(context.TODO(), &configMap)).To(Succeed())

		for k := range configMap.Data {
			elements := strings.Split(configMap.Data[k], separator)
			for i := range elements {
				if elements[i] == "" {
					continue
				}
				policy, err := k8s_utils.GetUnstructured([]byte(elements[i]))
				Expect(err).To(BeNil())
				Expect(policy).ToNot(BeNil())

				networkPolicy := &networkingv1.NetworkPolicy{}
				err = runtime.DefaultUnstructuredConverter.
					FromUnstructured(policy.UnstructuredContent(), &networkPolicy)
				Expect(err).To(BeNil())

				Expect(len(networkPolicy.Spec.Ingress)).ToNot(BeZero())
				Expect(len(networkPolicy.Spec.Ingress[0].Ports)).ToNot(BeZero())
			}
		}
	})

	It("instantiateDataSection", func() {
		key := "body"
		content := map[string]string{
			key: `    {{ $data := "hoge.com/fuga" }}
    apiVersion: v1
    kind: ConfigMap
    metadata:
      name: test-config
      namespace: {{ .Resource.metadata.name }}
    data:
      data: {{ $data }}`,
		}

		ns := `apiVersion: v1
kind: Namespace
metadata:
  name: test
  labels:
    test: enabled
  annotations:
    hoge.com/fuga: piyo.com/piyo`

		u, err := k8s_utils.GetUnstructured([]byte(ns))
		Expect(err).To(BeNil())
		Expect(u).ToNot(BeNil())

		object := controllers.CurrentObject{
			Resource: u.UnstructuredContent(),
		}

		result, err := controllers.InstantiateDataSection(randomString(), content, object, false, logger)
		Expect(err).To(BeNil())
		Expect(len(result)).To(Equal(1))

		u, err = k8s_utils.GetUnstructured([]byte(result[key]))
		Expect(err).To(BeNil())

		cm := &corev1.ConfigMap{}
		err = runtime.DefaultUnstructuredConverter.
			FromUnstructured(u.UnstructuredContent(), cm)
		Expect(err).To(BeNil())
		Expect(cm.Namespace).To(Equal("test"))
		Expect(len(cm.Data)).To(Equal(1))
		Expect(cm.Data["data"]).To(Equal("hoge.com/fuga"))
	})

	It("instantiateFromGeneratorsPerResource instantiates from SecretGenerator", func() {
		token := []byte(randomString())
		// This is the resource in the managed cluster that created the event.
		// The eventReport instance test creates later on, contains it in its report.
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: randomString(),
			},
			Data: map[string][]byte{
				"token": token,
			},
		}

		eventSourceName := randomString()
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeCapi

		// This is the namespace where cluster and eventReport will be
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: clusterNamespace,
			},
		}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		// This is the cluster the eventReport is for
		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: clusterNamespace,
				Name:      clusterName,
			},
		}
		Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())

		Expect(addTypeInformationToObject(scheme, secret)).To(Succeed())

		uContent, err := runtime.DefaultUnstructuredConverter.ToUnstructured(secret)
		Expect(err).To(BeNil())

		u := &unstructured.Unstructured{}
		u.SetUnstructuredContent(uContent)

		result := ""

		tmpJson, jsonErr := u.MarshalJSON()
		Expect(jsonErr).To(BeNil())
		result += string(tmpJson)
		result += separator

		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: clusterNamespace,
				Name:      randomString(),
				Labels:    libsveltosv1beta1.GetEventReportLabels(eventSourceName, clusterName, &clusterType),
			},
			Spec: libsveltosv1beta1.EventReportSpec{
				MatchingResources: []corev1.ObjectReference{
					{Kind: secretKind, APIVersion: corev1.SchemeGroupVersion.String(),
						Namespace: secret.Namespace, Name: secret.Name},
				},
				Resources:        []byte(result),
				ClusterNamespace: clusterNamespace,
				ClusterName:      clusterName,
				ClusterType:      clusterType,
				EventSourceName:  eventSourceName,
			},
		}

		Expect(testEnv.Create(context.TODO(), eventReport)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, eventReport)).To(Succeed())

		//nolint: gosec // just a test
		secretData := `kind: ConfigMap
apiVersion: v1
metadata:
  name: "{{ .Cluster.metadata.name }}"
  namespace: "{{ .Cluster.metadata.namespace }}"
data:
  token: "{{ .Resource.data.token }}"`

		// Create a Secret that EventTrigger will reference in its SecretGenerator
		// Event-manager will generate a new Secret by instantiating this one using
		// event/cluster data
		secretGenerator := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: ns.Name,
				Name:      randomString(),
				Annotations: map[string]string{
					v1beta1.InstantiateAnnotation: labelValueOk,
				},
			},
			Type: libsveltosv1beta1.ClusterProfileSecretType,
			Data: map[string][]byte{
				"configmap.yaml": []byte(secretData),
			},
		}

		Expect(testEnv.Create(context.TODO(), secretGenerator)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, secretGenerator)).To(Succeed())

		eventTrigger := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{Name: randomString()},
			Spec: v1beta1.EventTriggerSpec{
				EventSourceName: eventSourceName,
				SecretGenerator: []v1beta1.GeneratorReference{
					{
						Namespace:                      secretGenerator.Namespace,
						Name:                           secretGenerator.Name,
						InstantiatedResourceNameFormat: "{{ .Cluster.metadata.name}}-{{ .MatchingResource.Name }}-generated",
					},
				},
			},
		}

		Expect(testEnv.Create(context.TODO(), eventTrigger)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, eventTrigger)).To(Succeed())

		instantiatedSecrets, err := controllers.InstantiateFromGeneratorsPerResource(context.TODO(), testEnv.Client, eventTrigger, eventReport,
			clusterNamespace, clusterName, clusterType, logger)
		Expect(err).To(BeNil())
		Expect(len(instantiatedSecrets)).To(Equal(1))
		Expect(instantiatedSecrets[0].Name).To(Equal(fmt.Sprintf("%s-%s-generated", clusterName, secret.Name)))
	})

	It("getCloudEvents processes collected CloudEvents", func() {
		//nolint: lll // line with cloudEvent
		ce1String := `{"specversion":"1.0","id":"10001","source":"my.source","type":"my.type","subject":"mgianluc","datacontenttype":"application/json","data":{"message":"Hello message 1!"}}`
		ce1JsonData := []byte(ce1String)

		//nolint: lll // line with cloudEvent
		ce2String := `{"specversion":"1.0","id":"10002","source":"my.source","type":"my.type","subject":"mgianluc","datacontenttype":"application/json","data":{"message":"Hello message 2!"}}`
		ce2JsonData := []byte(ce2String)

		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: randomString(),
				Name:      randomString(),
			},
			Spec: libsveltosv1beta1.EventReportSpec{
				CloudEvents: [][]byte{ce1JsonData, ce2JsonData},
			},
		}

		result, err := controllers.GetCloudEvents(eventReport, logger)
		Expect(err).To(BeNil())
		Expect(len(result)).To(Equal(2))
		Expect(result[0]["specversion"]).To(Equal("1.0"))
		Expect(result[0]["id"]).To(Equal("10001"))
		Expect(result[1]["id"]).To(Equal("10002"))
	})

	It("appendCloudEventClusterProfiles appens all clusterProfiles created because of CloudEvents", func() {
		eventTriggerName := randomString()
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeSveltos

		eventSourceName := randomString()
		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: map[string]string{
					libsveltosv1beta1.EventSourceNameLabel: eventSourceName,
				},
			},
		}

		lbls := controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName, eventTriggerName,
			eventReport, clusterType)
		lbls["eventtrigger.lib.projectsveltos.io/cesource"] = randomString()
		lbls["eventtrigger.lib.projectsveltos.io/cesubject"] = randomString()

		// ClusterProfile created because of CloudEvents have eventtrigger.lib.projectsveltos.io/cesource label
		clusterProfile := &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{
				Name:   randomString(),
				Labels: lbls,
			},
		}

		// This clusterProfile does not have cloudevent labels
		clusterProfile2 := &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName, eventTriggerName,
					eventReport, clusterType),
			},
		}

		Expect(testEnv.Create(context.TODO(), clusterProfile)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, clusterProfile)).To(Succeed())
		Expect(testEnv.Create(context.TODO(), clusterProfile2)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, clusterProfile2)).To(Succeed())

		clusterProfiles := []*configv1beta1.ClusterProfile{}
		clusterProfiles, err := controllers.AppendCloudEventClusterProfiles(context.TODO(), testEnv.Client,
			clusterNamespace, clusterName, eventTriggerName, clusterType, eventReport, clusterProfiles)
		Expect(err).To(BeNil())
		Expect(len(clusterProfiles)).To(Equal(1))
		Expect(clusterProfiles[0].Name).To(Equal(clusterProfile.Name))
	})

	It("deleteInstantiatedFromGenerators removes ConfigMap and Secret instances created due to Generators", func() {
		eventTrigger := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}

		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeSveltos

		eventSourceName := randomString()
		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: map[string]string{
					libsveltosv1beta1.EventSourceNameLabel: eventSourceName,
				},
			},
		}

		lbls := controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName, eventTrigger.Name,
			eventReport, clusterType)

		ce := event.New()
		ce.SetSubject(randomString())
		ce.SetSource(randomString())

		//nolint: lll // line with cloudEvent
		ceString := fmt.Sprintf(`{"specversion":"1.0","id":"10001","source":%q,"type":"my.type","subject":%q,"datacontenttype":"application/json","data":{"message":"Hello message 1!"}}`,
			ce.Context.GetSource(), ce.Context.GetSubject())
		ceJsonData := []byte(ceString)

		var ceMap map[string]interface{}
		Expect(json.Unmarshal(ceJsonData, &ceMap)).To(Succeed())

		lbls["eventtrigger.lib.projectsveltos.io/cesource"] = ce.Context.GetSource()
		lbls["eventtrigger.lib.projectsveltos.io/cesubject"] = ce.Context.GetSubject()

		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: clusterNamespace,
			},
		}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		// Secret not created because of generators, generators label missing
		secret1 := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: clusterNamespace,
				Labels:    lbls,
			},
			Type: libsveltosv1beta1.ClusterProfileSecretType,
		}

		// ConfigMap not created because of generators, generators label missing
		configMap1 := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: clusterNamespace,
				Labels:    lbls,
			},
		}

		lbls["eventtrigger.lib.projectsveltos.io/fromgenerator"] = labelValueOk
		// Secret created because of generators, generators label present
		secret2 := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: clusterNamespace,
				Labels:    lbls,
			},
			Type: libsveltosv1beta1.ClusterProfileSecretType,
		}

		// ConfigMap created because of generators, generators label present
		configMap2 := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: clusterNamespace,
				Labels:    lbls,
			},
		}

		Expect(testEnv.Create(context.TODO(), secret1)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, secret1)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), configMap1)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, configMap1)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), secret2)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, secret2)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), configMap2)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, configMap2)).To(Succeed())

		Expect(controllers.DeleteInstantiatedFromGenerators(context.TODO(), testEnv.Client, clusterNamespace,
			clusterName, clusterType, eventTrigger, eventReport, ceMap, logger)).To(Succeed())

		// Secret1 must be deleted
		Eventually(func() bool {
			currentSecret := &corev1.Secret{}
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: secret1.Namespace, Name: secret1.Name}, currentSecret)
			if err == nil {
				return currentSecret.DeletionTimestamp.IsZero()
			}
			return apierrors.IsNotFound(err)
		}, timeout, pollingInterval).Should(BeTrue())

		// ConfigMap1 must be deleted
		Eventually(func() bool {
			currentConfigMap := &corev1.ConfigMap{}
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: configMap1.Namespace, Name: configMap1.Name}, currentConfigMap)
			if err == nil {
				return currentConfigMap.DeletionTimestamp.IsZero()
			}
			return apierrors.IsNotFound(err)
		}, timeout, pollingInterval).Should(BeTrue())

		// Secret2 must exist
		currentSecret := &corev1.Secret{}
		err := testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: secret2.Namespace, Name: secret2.Name}, currentSecret)
		Expect(err).To(BeNil())

		// ConfigMap2 must exist
		currentConfigMap := &corev1.ConfigMap{}
		err = testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: configMap2.Namespace, Name: configMap2.Name}, currentConfigMap)
		Expect(err).To(BeNil())
	})

	It("removeClusterProfiles deletes ClusterProfiles from a previously referenced EventSource", func() {
		eventTriggerName := randomString()
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeSveltos

		oldEventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: map[string]string{
					libsveltosv1beta1.EventSourceNameLabel: randomString(),
				},
			},
		}

		newEventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: map[string]string{
					libsveltosv1beta1.EventSourceNameLabel: randomString(),
				},
			},
		}

		// ClusterProfile created when old EventSource was referenced
		staleClusterProfile := &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName,
					eventTriggerName, oldEventReport, clusterType),
			},
		}

		// ClusterProfile created for the current (new) EventSource
		currentClusterProfile := &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName,
					eventTriggerName, newEventReport, clusterType),
			},
		}

		eventTrigger := &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{Name: eventTriggerName},
		}

		initObjects := []client.Object{staleClusterProfile, currentClusterProfile, eventTrigger}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		staleFound, err := controllers.RemoveClusterProfiles(context.TODO(), c, clusterNamespace, clusterName,
			clusterType, eventTrigger, newEventReport,
			[]*configv1beta1.ClusterProfile{currentClusterProfile}, logger)
		Expect(err).NotTo(HaveOccurred())
		Expect(staleFound).To(BeTrue())

		clusterProfileList := &configv1beta1.ClusterProfileList{}
		Expect(c.List(context.TODO(), clusterProfileList)).To(Succeed())
		Expect(len(clusterProfileList.Items)).To(Equal(1))
		Expect(clusterProfileList.Items[0].Name).To(Equal(currentClusterProfile.Name))
	})

	It("removeConfigMaps deletes ConfigMaps from a previously referenced EventSource", func() {
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeCapi
		eventTriggerName := randomString()

		oldEventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: map[string]string{
					libsveltosv1beta1.EventSourceNameLabel: randomString(),
				},
			},
		}

		newEventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: map[string]string{
					libsveltosv1beta1.EventSourceNameLabel: randomString(),
				},
			},
		}

		// ConfigMap created when old EventSource was referenced
		staleConfigMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: sveltosNamespace,
				Name:      randomString(),
				Labels: controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName,
					eventTriggerName, oldEventReport, clusterType),
			},
			Data: map[string]string{randomString(): randomString()},
		}

		// ConfigMap created for the current (new) EventSource
		currentConfigMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: sveltosNamespace,
				Name:      randomString(),
				Labels: controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName,
					eventTriggerName, newEventReport, clusterType),
			},
			Data: map[string]string{randomString(): randomString()},
		}

		initObjects := []client.Object{staleConfigMap, currentConfigMap}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		eventTrigger := v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{Name: eventTriggerName},
		}
		policyRefs := map[libsveltosv1beta1.PolicyRef]bool{
			{
				Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
				Namespace: currentConfigMap.Namespace,
				Name:      currentConfigMap.Name,
			}: true,
		}

		Expect(controllers.RemoveConfigMaps(context.TODO(), c, clusterNamespace, clusterName,
			clusterType, &eventTrigger, newEventReport, policyRefs, logger)).To(Succeed())

		configMapList := &corev1.ConfigMapList{}
		Expect(c.List(context.TODO(), configMapList,
			client.InNamespace(sveltosNamespace))).To(Succeed())
		Expect(len(configMapList.Items)).To(Equal(1))
		Expect(configMapList.Items[0].Name).To(Equal(currentConfigMap.Name))
	})

	It("removeSecrets deletes Secrets from a previously referenced EventSource", func() {
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeCapi
		eventTriggerName := randomString()

		oldEventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: map[string]string{
					libsveltosv1beta1.EventSourceNameLabel: randomString(),
				},
			},
		}

		newEventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: map[string]string{
					libsveltosv1beta1.EventSourceNameLabel: randomString(),
				},
			},
		}

		// Secret created when old EventSource was referenced
		staleSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: sveltosNamespace,
				Name:      randomString(),
				Labels: controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName,
					eventTriggerName, oldEventReport, clusterType),
			},
			Type: libsveltosv1beta1.ClusterProfileSecretType,
			Data: map[string][]byte{randomString(): []byte(randomString())},
		}

		// Secret created for the current (new) EventSource
		currentSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: sveltosNamespace,
				Name:      randomString(),
				Labels: controllers.GetInstantiatedObjectLabels(clusterNamespace, clusterName,
					eventTriggerName, newEventReport, clusterType),
			},
			Type: libsveltosv1beta1.ClusterProfileSecretType,
			Data: map[string][]byte{randomString(): []byte(randomString())},
		}

		initObjects := []client.Object{staleSecret, currentSecret}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		eventTrigger := v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{Name: eventTriggerName},
		}
		policyRefs := map[libsveltosv1beta1.PolicyRef]bool{
			{
				Kind:      string(libsveltosv1beta1.SecretReferencedResourceKind),
				Namespace: currentSecret.Namespace,
				Name:      currentSecret.Name,
			}: true,
		}

		Expect(controllers.RemoveSecrets(context.TODO(), c, clusterNamespace, clusterName,
			clusterType, &eventTrigger, newEventReport, policyRefs, logger)).To(Succeed())

		secretList := &corev1.SecretList{}
		Expect(c.List(context.TODO(), secretList,
			client.InNamespace(sveltosNamespace))).To(Succeed())
		Expect(len(secretList.Items)).To(Equal(1))
		Expect(secretList.Items[0].Name).To(Equal(currentSecret.Name))
	})

	It("incrementZeroMatchCount increments per (EventReport, EventTrigger) key", func() {
		controllers.ResetZeroMatchCounters()

		er := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: randomString(),
				Name:      randomString(),
			},
		}
		etName := randomString()

		Expect(controllers.IncrementZeroMatchCount(er, etName)).To(Equal(1))
		Expect(controllers.IncrementZeroMatchCount(er, etName)).To(Equal(2))
		Expect(controllers.IncrementZeroMatchCount(er, etName)).To(Equal(3))

		// A different EventTrigger name keeps its own counter.
		otherEtName := randomString()
		Expect(controllers.IncrementZeroMatchCount(er, otherEtName)).To(Equal(1))

		// A different EventReport keeps its own counter.
		er2 := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: randomString(),
				Name:      randomString(),
			},
		}
		Expect(controllers.IncrementZeroMatchCount(er2, etName)).To(Equal(1))
	})

	It("resetZeroMatchCount clears the counter", func() {
		controllers.ResetZeroMatchCounters()

		er := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: randomString(),
				Name:      randomString(),
			},
		}
		etName := randomString()

		controllers.IncrementZeroMatchCount(er, etName)
		controllers.IncrementZeroMatchCount(er, etName)
		controllers.ResetZeroMatchCount(er, etName)

		// After reset the counter starts from 1 again.
		Expect(controllers.IncrementZeroMatchCount(er, etName)).To(Equal(1))
	})

	It("zero-match counter reaches threshold and resets", func() {
		controllers.ResetZeroMatchCounters()

		er := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: randomString(),
				Name:      randomString(),
			},
		}
		etName := randomString()

		threshold := controllers.ZeroMatchThreshold
		for i := 1; i < threshold; i++ {
			Expect(controllers.IncrementZeroMatchCount(er, etName)).To(Equal(i))
		}
		// Reaching the threshold.
		Expect(controllers.IncrementZeroMatchCount(er, etName)).To(Equal(threshold))

		// After the caller resets on threshold, next increment starts at 1.
		controllers.ResetZeroMatchCount(er, etName)
		Expect(controllers.IncrementZeroMatchCount(er, etName)).To(Equal(1))
	})
})

func validateLabels(labels map[string]string, clusterRef *corev1.ObjectReference,
	eventTriggerName string, referencedResource client.Object) {

	v := labels[controllers.ReferencedResourceNamespaceLabel]
	Expect(v).To(Equal(referencedResource.GetNamespace()))
	v = labels[controllers.ReferencedResourceNameLabel]
	Expect(v).To(Equal(referencedResource.GetName()))

	expectedLabels := controllers.GetInstantiatedObjectLabels(clusterRef.Namespace,
		clusterRef.Name, eventTriggerName, nil, clusterproxy.GetClusterType(clusterRef))

	for k := range expectedLabels {
		v = labels[k]
		Expect(v).To(Equal(expectedLabels[k]))
	}
}

const (
	testEksChartsRepoURL    = "https://aws.github.io/eks-charts"
	testAWSLBControllerName = "aws-load-balancer-controller"
	testKubeSystemNamespace = "kube-system"
	testResourceDataKey     = "Resource"
	testMetadataDataKey     = "metadata"
	testControlPlaneCluster = "my-cluster-control-plane"
	testNameDataKey         = "name"
	testFluxSystemName      = "flux-system"
)

var _ = Describe("InstantiateHelmCharts and InstantiateKustomizationRefs", func() {
	// Regression test for a bug where the whole helmCharts/kustomizationRefs slice was
	// JSON-marshaled and templated as one blob: JSON-escaping a quoted string literal used as
	// a function argument inside a template action (e.g. `replace "-control-plane" ""`) turned
	// it into `replace \"-control-plane\" \"\"`, which Go's template parser rejects with
	// `unexpected "\\" in operand`. Fields are now instantiated one at a time instead.

	var logger logr.Logger
	var e *v1beta1.EventTrigger

	BeforeEach(func() {
		logger = textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))
		e = &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}
	})

	It("InstantiateHelmCharts succeeds with a quoted string literal function argument", func() {
		helmCharts := []configv1beta1.HelmChart{
			{
				RepositoryURL:    testEksChartsRepoURL,
				RepositoryName:   "eks",
				ChartName:        testAWSLBControllerName,
				ChartVersion:     "3.4.0",
				ReleaseName:      testAWSLBControllerName,
				ReleaseNamespace: testKubeSystemNamespace,
				HelmChartAction:  configv1beta1.HelmChartActionInstall,
				Values: `clusterName: {{ .Resource.metadata.name | replace "-control-plane" "" }}
`,
			},
		}

		data := map[string]interface{}{
			testResourceDataKey: map[string]interface{}{
				testMetadataDataKey: map[string]interface{}{
					testNameDataKey: testControlPlaneCluster,
				},
			},
		}

		instantiated, err := controllers.InstantiateHelmCharts(context.TODO(), nil, e,
			randomString(), randomString(), helmCharts, data, nil, logger)
		Expect(err).To(BeNil())
		Expect(instantiated).To(HaveLen(1))
		Expect(instantiated[0].Values).To(Equal("clusterName: my-cluster\n"))

		// the original slice passed in must be untouched (no aliasing/mutation)
		Expect(helmCharts[0].Values).To(ContainSubstring(`replace "-control-plane" ""`))
	})

	It("InstantiateHelmCharts does not mutate or alias the input across repeated calls", func() {
		helmCharts := []configv1beta1.HelmChart{
			{
				RepositoryURL:    testEksChartsRepoURL,
				ReleaseName:      "{{ .Resource.metadata.name }}",
				ReleaseNamespace: testKubeSystemNamespace,
				Values:           "clusterName: {{ .Resource.metadata.name }}\n",
			},
		}

		dataOne := map[string]interface{}{
			testResourceDataKey: map[string]interface{}{testMetadataDataKey: map[string]interface{}{testNameDataKey: "cluster-one"}},
		}
		dataTwo := map[string]interface{}{
			testResourceDataKey: map[string]interface{}{testMetadataDataKey: map[string]interface{}{testNameDataKey: "cluster-two"}},
		}

		instantiatedOne, err := controllers.InstantiateHelmCharts(context.TODO(), nil, e,
			randomString(), randomString(), helmCharts, dataOne, nil, logger)
		Expect(err).To(BeNil())
		Expect(instantiatedOne[0].ReleaseName).To(Equal("cluster-one"))
		Expect(instantiatedOne[0].Values).To(Equal("clusterName: cluster-one\n"))

		// original input must still hold the raw, un-instantiated template text
		Expect(helmCharts[0].ReleaseName).To(Equal("{{ .Resource.metadata.name }}"))
		Expect(helmCharts[0].Values).To(Equal("clusterName: {{ .Resource.metadata.name }}\n"))

		instantiatedTwo, err := controllers.InstantiateHelmCharts(context.TODO(), nil, e,
			randomString(), randomString(), helmCharts, dataTwo, nil, logger)
		Expect(err).To(BeNil())
		Expect(instantiatedTwo[0].ReleaseName).To(Equal("cluster-two"))
		Expect(instantiatedTwo[0].Values).To(Equal("clusterName: cluster-two\n"))

		// first result must not have been retroactively changed by the second call
		Expect(instantiatedOne[0].ReleaseName).To(Equal("cluster-one"))
	})

	It("InstantiateKustomizationRefs succeeds with a quoted string literal function argument", func() {
		kustomizationRefs := []configv1beta1.KustomizationRef{
			{
				Namespace: testFluxSystemName,
				Name:      testFluxSystemName,
				Kind:      "GitRepository",
				Path:      `./kustomize-resources/{{ .Resource.metadata.name | replace "-control-plane" "" }}/`,
				Values: map[string]string{
					"region": `{{ .Resource.metadata.labels.awsAccount | replace "-" "" }}`,
				},
			},
		}

		data := map[string]interface{}{
			testResourceDataKey: map[string]interface{}{
				testMetadataDataKey: map[string]interface{}{
					testNameDataKey: testControlPlaneCluster,
					"labels":        map[string]interface{}{"awsAccount": "111-222"},
				},
			},
		}

		instantiated, err := controllers.InstantiateKustomizationRefs(context.TODO(), nil, e,
			randomString(), randomString(), kustomizationRefs, data, nil, logger)
		Expect(err).To(BeNil())
		Expect(instantiated).To(HaveLen(1))
		Expect(instantiated[0].Path).To(Equal("./kustomize-resources/my-cluster/"))
		Expect(instantiated[0].Values["region"]).To(Equal("111222"))

		// the original slice passed in must be untouched (no aliasing/mutation)
		Expect(kustomizationRefs[0].Path).To(ContainSubstring(`replace "-control-plane" ""`))
	})
})

var _ = Describe("InstantiatePatchesFromWithResource and InstantiatePatchesFromWithAllResources", func() {
	// Regression test for a bug where both functions declared their result with
	// `var valuesFrom []configv1beta1.ValueFrom` and then called `copy(valuesFrom,
	// e.Spec.PatchesFrom)`: copy into a nil, zero-length slice always copies zero
	// elements, so the function returned an empty slice no matter how many entries
	// PatchesFrom actually had.

	var logger logr.Logger
	var e *v1beta1.EventTrigger
	var patchesFrom []configv1beta1.ValueFrom
	var configMap *corev1.ConfigMap

	BeforeEach(func() {
		logger = textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))

		configMap = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: testKubeSystemNamespace,
				Name:      randomString(),
			},
		}

		patchesFrom = []configv1beta1.ValueFrom{
			{
				Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
				Namespace: configMap.Namespace,
				Name:      configMap.Name,
			},
		}

		e = &v1beta1.EventTrigger{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: v1beta1.EventTriggerSpec{
				PatchesFrom: patchesFrom,
			},
		}
	})

	It("InstantiatePatchesFromWithResource returns one entry per configured PatchesFrom", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap).Build()

		instantiated, err := controllers.InstantiatePatchesFromWithResource(context.TODO(), c, e,
			randomString(), randomString(), map[string]interface{}{}, nil, logger)
		Expect(err).To(BeNil())
		Expect(instantiated).To(HaveLen(1))
		Expect(instantiated[0].Namespace).To(Equal(configMap.Namespace))
		Expect(instantiated[0].Name).To(Equal(configMap.Name))

		// the original slice on the EventTrigger must be untouched (no aliasing/mutation)
		Expect(e.Spec.PatchesFrom).To(HaveLen(1))
		Expect(e.Spec.PatchesFrom[0].Name).To(Equal(configMap.Name))
	})

	It("InstantiatePatchesFromWithAllResources returns one entry per configured PatchesFrom", func() {
		secondConfigMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: testKubeSystemNamespace,
				Name:      randomString(),
			},
		}
		e.Spec.PatchesFrom = append(e.Spec.PatchesFrom, configv1beta1.ValueFrom{
			Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			Namespace: secondConfigMap.Namespace,
			Name:      secondConfigMap.Name,
		})

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, secondConfigMap).Build()

		instantiated, err := controllers.InstantiatePatchesFromWithAllResources(context.TODO(), c, e,
			randomString(), randomString(), map[string]interface{}{}, nil, logger)
		Expect(err).To(BeNil())
		Expect(instantiated).To(HaveLen(2))
		Expect(instantiated[0].Name).To(Equal(configMap.Name))
		Expect(instantiated[1].Name).To(Equal(secondConfigMap.Name))
	})
})
