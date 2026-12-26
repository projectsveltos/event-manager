/*
Copyright 2023. projectsveltos.io. All rights reserved.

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
	"sync"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2/textlogger"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/projectsveltos/event-manager/api/v1beta1"
	"github.com/projectsveltos/event-manager/controllers"
	"github.com/projectsveltos/event-manager/pkg/scope"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	fakedeployer "github.com/projectsveltos/libsveltos/lib/deployer/fake"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
)

const (
	controllerNameEventManager = "event-manager"
)

func getEventTriggerInstance(name, eventSourceName string) *v1beta1.EventTrigger {
	return &v1beta1.EventTrigger{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Spec: v1beta1.EventTriggerSpec{
			SourceClusterSelector: libsveltosv1beta1.Selector{
				LabelSelector: metav1.LabelSelector{
					MatchLabels: map[string]string{
						"bar": "foo",
					},
				},
			},
			EventSourceName: eventSourceName,
		},
	}
}

var _ = Describe("EventTrigger: Reconciler", func() {
	var resource *v1beta1.EventTrigger
	var eventSourceName string
	var logger logr.Logger

	BeforeEach(func() {
		eventSourceName = randomString()
		resource = getEventTriggerInstance(randomString(), eventSourceName)
		logger = textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))
	})

	It("Adds finalizer", func() {
		initObjects := []client.Object{
			resource,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		dep := fakedeployer.GetClient(context.TODO(), logger, c)
		controllers.RegisterFeatures(dep, logger)

		reconciler := controllers.EventTriggerReconciler{
			Client:           c,
			Deployer:         dep,
			Scheme:           c.Scheme(),
			Mux:              sync.Mutex{},
			ClusterMap:       make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToClusterMap:     make(map[types.NamespacedName]*libsveltosset.Set),
			EventTriggers:    make(map[corev1.ObjectReference]libsveltosv1beta1.Selector),
			EventSourceMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToEventSourceMap: make(map[types.NamespacedName]*libsveltosset.Set),
			ClusterSetMap:    make(map[corev1.ObjectReference]*libsveltosset.Set),
		}
		resourceName := client.ObjectKey{
			Name: resource.Name,
		}
		_, err := reconciler.Reconcile(context.TODO(), ctrl.Request{
			NamespacedName: resourceName,
		})
		Expect(err).ToNot(HaveOccurred())

		currentChc := &v1beta1.EventTrigger{}
		err = c.Get(context.TODO(), resourceName, currentChc)
		Expect(err).ToNot(HaveOccurred())
		Expect(
			controllerutil.ContainsFinalizer(
				currentChc,
				v1beta1.EventTriggerFinalizer,
			),
		).Should(BeTrue())
	})

	It("Remove finalizer", func() {
		Expect(controllerutil.AddFinalizer(resource, v1beta1.EventTriggerFinalizer)).To(BeTrue())

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: randomString(),
				Name:      randomString(),
			},
		}

		Expect(addTypeInformationToObject(scheme, cluster)).To(Succeed())

		initObjects := []client.Object{
			resource,
			cluster,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		resourceName := client.ObjectKey{
			Name: resource.Name,
		}

		currentResource := &v1beta1.EventTrigger{}

		Expect(c.Get(context.TODO(), resourceName, currentResource)).To(Succeed())
		Expect(c.Delete(context.TODO(), currentResource)).To(Succeed())

		Expect(c.Get(context.TODO(), resourceName, currentResource)).To(Succeed())
		currentResource.Status.ClusterInfo = []libsveltosv1beta1.ClusterInfo{
			{
				Cluster: corev1.ObjectReference{
					Namespace:  cluster.Namespace,
					Name:       cluster.Name,
					APIVersion: cluster.APIVersion,
					Kind:       cluster.Kind,
				},
				Status: libsveltosv1beta1.SveltosStatusProvisioned,
				Hash:   []byte(randomString()),
			},
		}

		Expect(c.Status().Update(context.TODO(), currentResource)).To(Succeed())

		dep := fakedeployer.GetClient(context.TODO(), logger, c)
		Expect(dep.RegisterFeatureID(v1beta1.FeatureEventTrigger)).To(Succeed())

		reconciler := controllers.EventTriggerReconciler{
			Client:           c,
			Deployer:         dep,
			Scheme:           c.Scheme(),
			Mux:              sync.Mutex{},
			ClusterMap:       make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToClusterMap:     make(map[types.NamespacedName]*libsveltosset.Set),
			EventTriggers:    make(map[corev1.ObjectReference]libsveltosv1beta1.Selector),
			EventSourceMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToEventSourceMap: make(map[types.NamespacedName]*libsveltosset.Set),
			ClusterSetMap:    make(map[corev1.ObjectReference]*libsveltosset.Set),
		}

		// Because EventTrigger is currently deployed in a Cluster (Status.ClusterCondition is set
		// indicating that) Reconcile won't be removed Finalizer
		_, err := reconciler.Reconcile(context.TODO(), ctrl.Request{
			NamespacedName: resourceName,
		})
		Expect(err).ToNot(HaveOccurred())

		err = c.Get(context.TODO(), resourceName, currentResource)
		Expect(err).ToNot(HaveOccurred())
		Expect(controllerutil.ContainsFinalizer(currentResource, v1beta1.EventTriggerFinalizer)).To(BeTrue())

		Expect(c.Get(context.TODO(), resourceName, currentResource)).To(Succeed())

		currentResource.Status.ClusterInfo = []libsveltosv1beta1.ClusterInfo{}
		Expect(c.Status().Update(context.TODO(), currentResource)).To(Succeed())

		// Because EventTrigger is currently deployed nowhere (Status.ClusterCondition is set
		// indicating that) Reconcile will be removed Finalizer
		_, err = reconciler.Reconcile(context.TODO(), ctrl.Request{
			NamespacedName: resourceName,
		})
		Expect(err).ToNot(HaveOccurred())

		err = c.Get(context.TODO(), resourceName, currentResource)
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("Remove finalizer removes the metric series of the EventTrigger", func() {
		Expect(controllerutil.AddFinalizer(resource, v1beta1.EventTriggerFinalizer)).To(BeTrue())

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: randomString(),
				Name:      randomString(),
			},
		}
		Expect(addTypeInformationToObject(scheme, cluster)).To(Succeed())

		clusterRef := corev1.ObjectReference{
			Namespace: cluster.Namespace, Name: cluster.Name, APIVersion: cluster.APIVersion, Kind: cluster.Kind,
		}
		// goneClusterRef points to a cluster that no longer exists, so it is removed on the first reconcile.
		goneClusterRef := corev1.ObjectReference{
			Namespace: randomString(), Name: randomString(), APIVersion: cluster.APIVersion, Kind: cluster.Kind,
		}

		initObjects := []client.Object{
			resource,
			cluster,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		resourceName := client.ObjectKey{
			Name: resource.Name,
		}

		currentResource := &v1beta1.EventTrigger{}
		Expect(c.Get(context.TODO(), resourceName, currentResource)).To(Succeed())
		Expect(c.Delete(context.TODO(), currentResource)).To(Succeed())

		Expect(c.Get(context.TODO(), resourceName, currentResource)).To(Succeed())
		currentResource.Status.ClusterInfo = []libsveltosv1beta1.ClusterInfo{
			{Cluster: clusterRef, Status: libsveltosv1beta1.SveltosStatusProvisioned, Hash: []byte(randomString())},
			{Cluster: goneClusterRef, Status: libsveltosv1beta1.SveltosStatusProvisioned, Hash: []byte(randomString())},
		}
		Expect(c.Status().Update(context.TODO(), currentResource)).To(Succeed())

		otherEventTrigger := randomString()
		for _, name := range []string{resource.Name, otherEventTrigger} {
			controllers.TrackMatchingClusters(name, 2, logger)
			recordEventTriggerClusterMetrics(name, &clusterRef, logger)
			recordEventTriggerClusterMetrics(name, &goneClusterRef, logger)
		}

		dep := fakedeployer.GetClient(context.TODO(), logger, c)
		controllers.RegisterFeatures(dep, logger)

		reconciler := controllers.EventTriggerReconciler{
			Client:           c,
			Deployer:         dep,
			Scheme:           c.Scheme(),
			Mux:              sync.Mutex{},
			ClusterMap:       make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToClusterMap:     make(map[types.NamespacedName]*libsveltosset.Set),
			EventTriggers:    make(map[corev1.ObjectReference]libsveltosv1beta1.Selector),
			EventSourceMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToEventSourceMap: make(map[types.NamespacedName]*libsveltosset.Set),
			ClusterSetMap:    make(map[corev1.ObjectReference]*libsveltosset.Set),
		}

		// The EventTrigger is removed from goneCluster, and is still being removed from cluster.
		_, err := reconciler.Reconcile(context.TODO(), ctrl.Request{
			NamespacedName: resourceName,
		})
		Expect(err).ToNot(HaveOccurred())

		Expect(c.Get(context.TODO(), resourceName, currentResource)).To(Succeed())
		Expect(controllerutil.ContainsFinalizer(currentResource, v1beta1.EventTriggerFinalizer)).To(BeTrue())
		Expect(currentResource.Status.ClusterInfo).To(HaveLen(1))

		for _, name := range eventTriggerClusterMetrics {
			Expect(hasMetricSeries(name, eventTriggerClusterLabels(resource.Name, &goneClusterRef))).To(BeFalse(), name)
			Expect(hasMetricSeries(name, eventTriggerClusterLabels(resource.Name, &clusterRef))).To(BeTrue(), name)
			Expect(hasMetricSeries(name, eventTriggerClusterLabels(otherEventTrigger, &goneClusterRef))).To(BeTrue(), name)
		}
		Expect(hasMetricSeries(matchingClustersMetric,
			map[string]string{eventTriggerNameMetricLabel: resource.Name})).To(BeTrue())

		// Once cluster is gone too, the finalizer is removed.
		Expect(c.Delete(context.TODO(), cluster)).To(Succeed())

		_, err = reconciler.Reconcile(context.TODO(), ctrl.Request{
			NamespacedName: resourceName,
		})
		Expect(err).ToNot(HaveOccurred())

		err = c.Get(context.TODO(), resourceName, currentResource)
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		for _, name := range eventTriggerClusterMetrics {
			Expect(hasMetricSeries(name, eventTriggerClusterLabels(resource.Name, &clusterRef))).To(BeFalse(), name)
			Expect(hasMetricSeries(name, eventTriggerClusterLabels(otherEventTrigger, &clusterRef))).To(BeTrue(), name)
		}
		Expect(hasMetricSeries(matchingClustersMetric,
			map[string]string{eventTriggerNameMetricLabel: resource.Name})).To(BeFalse())
		Expect(hasMetricSeries(matchingClustersMetric,
			map[string]string{eventTriggerNameMetricLabel: otherEventTrigger})).To(BeTrue())
	})

	It("Reconcile removes the metric series of a cluster the EventTrigger no longer matches", func() {
		Expect(controllerutil.AddFinalizer(resource, v1beta1.EventTriggerFinalizer)).To(BeTrue())

		eventSource := &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: eventSourceName,
			},
		}

		// No cluster matches the EventTrigger anymore, and this one is gone.
		goneClusterRef := corev1.ObjectReference{
			Namespace: randomString(), Name: randomString(),
			APIVersion: clusterv1.GroupVersion.String(), Kind: ClusterKind,
		}

		initObjects := []client.Object{
			resource,
			eventSource,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		resourceName := client.ObjectKey{
			Name: resource.Name,
		}

		currentResource := &v1beta1.EventTrigger{}
		Expect(c.Get(context.TODO(), resourceName, currentResource)).To(Succeed())
		currentResource.Status.ClusterInfo = []libsveltosv1beta1.ClusterInfo{
			{Cluster: goneClusterRef, Status: libsveltosv1beta1.SveltosStatusProvisioned, Hash: []byte(randomString())},
		}
		Expect(c.Status().Update(context.TODO(), currentResource)).To(Succeed())

		otherEventTrigger := randomString()
		for _, name := range []string{resource.Name, otherEventTrigger} {
			recordEventTriggerClusterMetrics(name, &goneClusterRef, logger)
		}

		dep := fakedeployer.GetClient(context.TODO(), logger, c)
		controllers.RegisterFeatures(dep, logger)

		reconciler := controllers.EventTriggerReconciler{
			Client:           c,
			Deployer:         dep,
			Scheme:           c.Scheme(),
			Mux:              sync.Mutex{},
			ClusterMap:       make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToClusterMap:     make(map[types.NamespacedName]*libsveltosset.Set),
			EventTriggers:    make(map[corev1.ObjectReference]libsveltosv1beta1.Selector),
			EventSourceMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToEventSourceMap: make(map[types.NamespacedName]*libsveltosset.Set),
			ClusterSetMap:    make(map[corev1.ObjectReference]*libsveltosset.Set),
		}

		_, err := reconciler.Reconcile(context.TODO(), ctrl.Request{
			NamespacedName: resourceName,
		})
		Expect(err).ToNot(HaveOccurred())

		Expect(c.Get(context.TODO(), resourceName, currentResource)).To(Succeed())
		Expect(currentResource.Status.ClusterInfo).To(BeEmpty())

		for _, name := range eventTriggerClusterMetrics {
			Expect(hasMetricSeries(name, eventTriggerClusterLabels(resource.Name, &goneClusterRef))).To(BeFalse(), name)
			Expect(hasMetricSeries(name, eventTriggerClusterLabels(otherEventTrigger, &goneClusterRef))).To(BeTrue(), name)
		}
		// The EventTrigger still exists, so its matching_clusters series stays.
		Expect(hasMetricSeries(matchingClustersMetric,
			map[string]string{eventTriggerNameMetricLabel: resource.Name})).To(BeTrue())
	})

	It("updateClusterInfo updates EventTrigger Status.ClusterInfo field", func() {
		initObjects := []client.Object{
			resource,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		dep := fakedeployer.GetClient(context.TODO(), logger, c)
		Expect(dep.RegisterFeatureID(v1beta1.FeatureEventTrigger)).To(Succeed())

		currentResource := &v1beta1.EventTrigger{}
		Expect(c.Get(context.TODO(), types.NamespacedName{Name: resource.Name}, currentResource)).To(Succeed())
		currentResource.Status.MatchingClusterRefs = []corev1.ObjectReference{
			{
				Namespace:  randomString(),
				Name:       randomString(),
				Kind:       ClusterKind,
				APIVersion: clusterv1.GroupVersion.String(),
			},
			{
				Namespace:  randomString(),
				Name:       randomString(),
				Kind:       libsveltosv1beta1.SveltosClusterKind,
				APIVersion: libsveltosv1beta1.GroupVersion.String(),
			},
		}

		Expect(c.Status().Update(context.TODO(), currentResource)).To(Succeed())

		reconciler := controllers.EventTriggerReconciler{
			Client:           c,
			Deployer:         dep,
			Scheme:           c.Scheme(),
			Mux:              sync.Mutex{},
			ClusterMap:       make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToClusterMap:     make(map[types.NamespacedName]*libsveltosset.Set),
			EventTriggers:    make(map[corev1.ObjectReference]libsveltosv1beta1.Selector),
			EventSourceMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToEventSourceMap: make(map[types.NamespacedName]*libsveltosset.Set),
			ClusterSetMap:    make(map[corev1.ObjectReference]*libsveltosset.Set),
		}

		resourceScope, err := scope.NewEventTriggerScope(scope.EventTriggerScopeParams{
			Client:         c,
			Logger:         logger,
			EventTrigger:   currentResource,
			ControllerName: controllerNameEventManager,
		})
		Expect(err).To(BeNil())

		Expect(controllers.UpdateClusterInfo(&reconciler, context.TODO(), resourceScope)).To(Succeed())
		Expect(resourceScope.PatchObject(context.TODO())).To(Succeed())

		Expect(c.Get(context.TODO(), types.NamespacedName{Name: resource.Name}, currentResource)).To(Succeed())
		Expect(currentResource.Status.ClusterInfo).ToNot(BeNil())
		Expect(len(currentResource.Status.ClusterInfo)).To(Equal(len(currentResource.Status.MatchingClusterRefs)))
	})

	It("cleanMaps cleans EventTriggerReconciler maps", func() {
		initObjects := []client.Object{
			resource,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		Expect(addTypeInformationToObject(scheme, resource)).To(Succeed())

		dep := fakedeployer.GetClient(context.TODO(), logger, c)
		Expect(dep.RegisterFeatureID(v1beta1.FeatureEventTrigger)).To(Succeed())

		reconciler := controllers.EventTriggerReconciler{
			Client:           c,
			Deployer:         dep,
			Scheme:           c.Scheme(),
			Mux:              sync.Mutex{},
			ClusterMap:       make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToClusterMap:     make(map[types.NamespacedName]*libsveltosset.Set),
			EventTriggers:    make(map[corev1.ObjectReference]libsveltosv1beta1.Selector),
			EventSourceMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToEventSourceMap: make(map[types.NamespacedName]*libsveltosset.Set),
			ClusterSetMap:    make(map[corev1.ObjectReference]*libsveltosset.Set),
		}
		resourceScope, err := scope.NewEventTriggerScope(scope.EventTriggerScopeParams{
			Client:         c,
			Logger:         logger,
			EventTrigger:   resource,
			ControllerName: controllerNameEventManager,
		})
		Expect(err).To(BeNil())

		resourceRef := controllers.GetKeyFromObject(scheme, resource)

		clusterInfo := &corev1.ObjectReference{Namespace: randomString(), Name: randomString(),
			Kind: libsveltosv1beta1.SveltosClusterKind, APIVersion: libsveltosv1beta1.GroupVersion.String()}
		controllers.GetConsumersForEntry(reconciler.ClusterMap, clusterInfo).Insert(resourceRef)

		clusterSetInfo := &corev1.ObjectReference{Name: randomString(),
			Kind: libsveltosv1beta1.ClusterSetKind, APIVersion: libsveltosv1beta1.GroupVersion.String()}
		controllers.GetConsumersForEntry(reconciler.ClusterSetMap, clusterSetInfo).Insert(resourceRef)

		reconciler.EventTriggers[*resourceRef] = resource.Spec.SourceClusterSelector

		controllers.CleanMaps(&reconciler, resourceScope)

		Expect(len(reconciler.ToClusterMap)).To(Equal(0))
		Expect(len(reconciler.ToEventSourceMap)).To(Equal(0))
		Expect(len(reconciler.EventTriggers)).To(Equal(0))
		Expect(len(reconciler.ClusterSetMap)).To(Equal(0))
	})

	It("updateMaps updates EventTriggerReconciler maps", func() {
		esName := randomString()

		resource.Spec.EventSourceName = esName

		clusterNamespace := randomString()
		clusterName := randomString()
		clusterSetName := randomString()

		resource.Spec.ClusterSetRefs = []string{clusterSetName}
		resource.Status.MatchingClusterRefs = []corev1.ObjectReference{
			{
				Kind:       libsveltosv1beta1.SveltosClusterKind,
				APIVersion: libsveltosv1beta1.GroupVersion.String(),
				Namespace:  clusterNamespace,
				Name:       clusterName,
			},
		}

		initObjects := []client.Object{
			resource,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		dep := fakedeployer.GetClient(context.TODO(), logger, c)
		Expect(dep.RegisterFeatureID(v1beta1.FeatureEventTrigger)).To(Succeed())

		reconciler := controllers.EventTriggerReconciler{
			Client:           c,
			Deployer:         dep,
			Scheme:           c.Scheme(),
			Mux:              sync.Mutex{},
			ClusterMap:       make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToClusterMap:     make(map[types.NamespacedName]*libsveltosset.Set),
			EventTriggers:    make(map[corev1.ObjectReference]libsveltosv1beta1.Selector),
			EventSourceMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToEventSourceMap: make(map[types.NamespacedName]*libsveltosset.Set),
			ClusterSetMap:    make(map[corev1.ObjectReference]*libsveltosset.Set),
		}
		resourceScope, err := scope.NewEventTriggerScope(scope.EventTriggerScopeParams{
			Client:         c,
			Logger:         logger,
			EventTrigger:   resource,
			ControllerName: controllerNameEventManager,
		})
		Expect(err).To(BeNil())

		Expect(controllers.UpdateMaps(&reconciler, resourceScope, logger)).To(Succeed())

		clusterInfo := &corev1.ObjectReference{Namespace: clusterNamespace, Name: clusterName,
			Kind: libsveltosv1beta1.SveltosClusterKind, APIVersion: libsveltosv1beta1.GroupVersion.String()}
		Expect(controllers.GetConsumersForEntry(reconciler.ClusterMap, clusterInfo).Len()).To(Equal(1))

		eventSourceInfo := &corev1.ObjectReference{Name: esName,
			Kind: libsveltosv1beta1.EventSourceKind, APIVersion: libsveltosv1beta1.GroupVersion.String()}
		Expect(controllers.GetConsumersForEntry(reconciler.EventSourceMap, eventSourceInfo).Len()).To(Equal(1))

		clusterSetInfo := &corev1.ObjectReference{Name: clusterSetName,
			Kind: libsveltosv1beta1.ClusterSetKind, APIVersion: libsveltosv1beta1.GroupVersion.String()}
		Expect(controllers.GetConsumersForEntry(reconciler.ClusterSetMap, clusterSetInfo).Len()).To(Equal(1))
	})

	It("getClustersFromClusterSets gets cluster selected by referenced clusterSet", func() {
		clusterSet1 := &libsveltosv1beta1.ClusterSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Status: libsveltosv1beta1.Status{
				SelectedClusterRefs: []corev1.ObjectReference{
					{
						Namespace: randomString(), Name: randomString(),
						Kind: libsveltosv1beta1.SveltosClusterKind, APIVersion: libsveltosv1beta1.GroupVersion.String(),
					},
					{
						Namespace: randomString(), Name: randomString(),
						Kind: libsveltosv1beta1.SveltosClusterKind, APIVersion: libsveltosv1beta1.GroupVersion.String(),
					},
				},
			},
		}

		clusterSet2 := &libsveltosv1beta1.ClusterSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Status: libsveltosv1beta1.Status{
				SelectedClusterRefs: []corev1.ObjectReference{
					{
						Namespace: randomString(), Name: randomString(),
						Kind: libsveltosv1beta1.SveltosClusterKind, APIVersion: libsveltosv1beta1.GroupVersion.String(),
					},
				},
			},
		}

		resource.Spec.ClusterSetRefs = []string{clusterSet1.Name, clusterSet2.Name}

		initObjects := []client.Object{
			clusterSet1,
			clusterSet2,
			resource,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		reconciler := &controllers.EventTriggerReconciler{
			Client:           c,
			Scheme:           c.Scheme(),
			Mux:              sync.Mutex{},
			ClusterMap:       make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToClusterMap:     make(map[types.NamespacedName]*libsveltosset.Set),
			EventTriggers:    make(map[corev1.ObjectReference]libsveltosv1beta1.Selector),
			EventSourceMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ToEventSourceMap: make(map[types.NamespacedName]*libsveltosset.Set),
		}

		clusters, err := controllers.GetClustersFromClusterSets(reconciler, context.TODO(),
			resource.Spec.ClusterSetRefs, logger)
		Expect(err).To(BeNil())
		Expect(clusters).ToNot(BeNil())

		for i := range clusterSet1.Status.SelectedClusterRefs {
			Expect(clusters).To(ContainElement(corev1.ObjectReference{
				Namespace:  clusterSet1.Status.SelectedClusterRefs[i].Namespace,
				Name:       clusterSet1.Status.SelectedClusterRefs[i].Name,
				Kind:       clusterSet1.Status.SelectedClusterRefs[i].Kind,
				APIVersion: clusterSet1.Status.SelectedClusterRefs[i].APIVersion,
			}))
		}
		for i := range clusterSet2.Status.SelectedClusterRefs {
			Expect(clusters).To(ContainElement(corev1.ObjectReference{
				Namespace:  clusterSet2.Status.SelectedClusterRefs[i].Namespace,
				Name:       clusterSet2.Status.SelectedClusterRefs[i].Name,
				Kind:       clusterSet2.Status.SelectedClusterRefs[i].Kind,
				APIVersion: clusterSet2.Status.SelectedClusterRefs[i].APIVersion,
			}))
		}
	})

	It("getClustersFromClusterSets ignores a ClusterSet with the Spread selection policy and logs an error", func() {
		packClusterSet := &libsveltosv1beta1.ClusterSet{
			ObjectMeta: metav1.ObjectMeta{Name: randomString()},
			Spec:       libsveltosv1beta1.Spec{SelectionPolicy: libsveltosv1beta1.SelectionPolicyPack},
			Status: libsveltosv1beta1.Status{
				SelectedClusterRefs: []corev1.ObjectReference{
					{
						Namespace: randomString(), Name: randomString(),
						Kind: libsveltosv1beta1.SveltosClusterKind, APIVersion: libsveltosv1beta1.GroupVersion.String(),
					},
				},
			},
		}

		// A Spread ClusterSet never has selected clusters: they are assigned per consumer. The cluster is set here
		// only to verify the ClusterSet is skipped and not just empty.
		spreadClusterSet := &libsveltosv1beta1.ClusterSet{
			ObjectMeta: metav1.ObjectMeta{Name: randomString()},
			Spec:       libsveltosv1beta1.Spec{SelectionPolicy: libsveltosv1beta1.SelectionPolicySpread},
			Status: libsveltosv1beta1.Status{
				SelectedClusterRefs: []corev1.ObjectReference{
					{
						Namespace: randomString(), Name: randomString(),
						Kind: libsveltosv1beta1.SveltosClusterKind, APIVersion: libsveltosv1beta1.GroupVersion.String(),
					},
				},
			},
		}

		initObjects := []client.Object{packClusterSet, spreadClusterSet}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(initObjects...).Build()

		reconciler := &controllers.EventTriggerReconciler{
			Client: c,
			Scheme: c.Scheme(),
		}

		var logged []string
		recorder := funcr.New(func(_, args string) { logged = append(logged, args) },
			funcr.Options{Verbosity: 10})

		clusters, err := controllers.GetClustersFromClusterSets(reconciler, context.TODO(),
			[]string{packClusterSet.Name, spreadClusterSet.Name}, recorder)
		Expect(err).To(BeNil())
		Expect(clusters).To(Equal(packClusterSet.Status.SelectedClusterRefs))

		Expect(logged).To(HaveLen(1))
		Expect(logged[0]).To(ContainSubstring(spreadClusterSet.Name))
		Expect(logged[0]).To(ContainSubstring("selectionPolicy Spread"))
	})
})
