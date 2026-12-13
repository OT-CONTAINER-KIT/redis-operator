package k8sutils

import (
	"context"
	"strconv"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/util/maps"
	"github.com/banzaicloud/k8s-objectmatcher/patch"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// redisClientPortName and redisBusPortName are the port names used on every
	// Redis service. They are matched by name when reading back allocated node
	// ports, because the order of ServicePort entries is not part of the API
	// contract.
	redisClientPortName    = "redis-client"
	redisBusPortName       = "redis-bus"
	sentinelClientPortName = "sentinel-client"
)

// exporterPortProvider return the exporter port if bool is true
type exporterPortProvider func() (port int, enable bool)

var disableMetrics exporterPortProvider = func() (int, bool) {
	return 0, false
}

func metricsPortProvider(exporter *commonapi.RedisExporter) exporterPortProvider {
	if exporter == nil {
		return disableMetrics
	}
	return func() (int, bool) {
		return ptr.Deref(exporter.Port, common.RedisExporterPort), exporter.Enabled
	}
}

// generateServiceDef generates service definition for Redis
func generateServiceDef(serviceMeta metav1.ObjectMeta, epp exporterPortProvider, ownerDef metav1.OwnerReference, headless bool, serviceType string, port int, extra ...corev1.ServicePort) *corev1.Service {
	var PortName string
	if serviceMeta.Labels["role"] == "sentinel" {
		PortName = sentinelClientPortName
	} else {
		PortName = redisClientPortName
	}
	service := &corev1.Service{
		TypeMeta:   generateMetaInformation("Service", "v1"),
		ObjectMeta: serviceMeta,
		Spec: corev1.ServiceSpec{
			Type:      generateServiceType(serviceType),
			ClusterIP: "",
			Selector:  maps.Copy(serviceMeta.GetLabels()),
			Ports: []corev1.ServicePort{
				{
					Name:       PortName,
					Port:       int32(port),
					TargetPort: intstr.FromInt(port),
					Protocol:   corev1.ProtocolTCP,
				},
			},
		},
	}
	if headless {
		service.Spec.ClusterIP = "None"
	}
	if exporterPort, ok := epp(); ok {
		redisExporterService := enableMetricsPort(exporterPort)
		service.Spec.Ports = append(service.Spec.Ports, *redisExporterService)
	}
	if len(extra) > 0 {
		service.Spec.Ports = append(service.Spec.Ports, extra...)
	}

	AddOwnerRefToObject(service, ownerDef)
	return service
}

// enableMetricsPort will enable the metrics for Redis service
func enableMetricsPort(port int) *corev1.ServicePort {
	return &corev1.ServicePort{
		Name:       common.RedisExporterPortName,
		Port:       int32(port),
		TargetPort: intstr.FromInt(port),
		Protocol:   corev1.ProtocolTCP,
	}
}

// generateServiceType generates service type
func generateServiceType(k8sServiceType string) corev1.ServiceType {
	var serviceType corev1.ServiceType
	switch k8sServiceType {
	case "LoadBalancer":
		serviceType = corev1.ServiceTypeLoadBalancer
	case "NodePort":
		serviceType = corev1.ServiceTypeNodePort
	case "ClusterIP":
		serviceType = corev1.ServiceTypeClusterIP
	default:
		serviceType = corev1.ServiceTypeClusterIP
	}
	return serviceType
}

// createService is a method to create service is Kubernetes
func createService(ctx context.Context, kusClient kubernetes.Interface, namespace string, service *corev1.Service) error {
	_, err := kusClient.CoreV1().Services(namespace).Create(ctx, service, metav1.CreateOptions{})
	if err != nil {
		log.FromContext(ctx).Error(err, "Redis service creation is failed")
		return err
	}
	log.FromContext(ctx).V(1).Info("Redis service creation is successful")
	return nil
}

// updateService is a method to update service is Kubernetes
func updateService(ctx context.Context, k8sClient kubernetes.Interface, namespace string, service *corev1.Service) error {
	_, err := k8sClient.CoreV1().Services(namespace).Update(ctx, service, metav1.UpdateOptions{})
	if err != nil {
		log.FromContext(ctx).Error(err, "Redis service update failed")
		return err
	}
	log.FromContext(ctx).V(1).Info("Redis service updated successfully")
	return nil
}

// deleteService is a method to delete a service in Kubernetes
func deleteService(ctx context.Context, k8sClient kubernetes.Interface, namespace string, name string) error {
	err := k8sClient.CoreV1().Services(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil {
		log.FromContext(ctx).Error(err, "Redis service deletion failed", "service", name)
		return err
	}
	log.FromContext(ctx).V(1).Info("Redis service deleted successfully", "service", name)
	return nil
}

// getService is a method to get service is Kubernetes
func getService(ctx context.Context, k8sClient kubernetes.Interface, namespace string, name string) (*corev1.Service, error) {
	getOpts := metav1.GetOptions{
		TypeMeta: generateMetaInformation("Service", "v1"),
	}
	serviceInfo, err := k8sClient.CoreV1().Services(namespace).Get(ctx, name, getOpts)
	if err != nil {
		log.FromContext(ctx).V(1).Info("Redis service get action is failed")
		return nil, err
	}
	log.FromContext(ctx).V(1).Info("Redis service get action is successful")
	return serviceInfo, nil
}

// CreateOrUpdateService method will create or update Redis service
func CreateOrUpdateService(ctx context.Context, namespace string, serviceMeta metav1.ObjectMeta, ownerDef metav1.OwnerReference, epp exporterPortProvider, headless bool, serviceType string, port int, cl kubernetes.Interface, extra ...corev1.ServicePort) error {
	// Callers may share one annotations map between Services, and it is modified below.
	serviceMeta.Annotations = maps.Copy(serviceMeta.Annotations)
	serviceDef := generateServiceDef(serviceMeta, epp, ownerDef, headless, serviceType, port, extra...)
	storedService, err := getService(ctx, cl, namespace, serviceMeta.GetName())
	if err != nil {
		if errors.IsNotFound(err) {
			if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(serviceDef); err != nil { //nolint:gocritic
				log.FromContext(ctx).Error(err, "Unable to patch redis service with compare annotations")
			}
			return createService(ctx, cl, namespace, serviceDef)
		}
		return err
	}
	return patchService(ctx, storedService, serviceDef, namespace, cl)
}

// patchService will patch Redis Kubernetes service
func patchService(ctx context.Context, storedService *corev1.Service, newService *corev1.Service, namespace string, cl kubernetes.Interface) error {
	// We want to try and keep this atomic as possible.
	newService.ResourceVersion = storedService.ResourceVersion
	newService.CreationTimestamp = storedService.CreationTimestamp
	newService.ManagedFields = storedService.ManagedFields
	newService.Finalizers = storedService.Finalizers

	if newService.Spec.Type == generateServiceType("ClusterIP") {
		newService.Spec.ClusterIP = storedService.Spec.ClusterIP
	}

	patchResult, err := patch.DefaultPatchMaker.Calculate(storedService, newService,
		patch.IgnoreStatusFields(),
		patch.IgnoreField("kind"),
		patch.IgnoreField("apiVersion"),
	)
	if err != nil {
		log.FromContext(ctx).Error(err, "Unable to patch redis service with comparison object")
		return err
	}
	if !patchResult.IsEmpty() {
		log.FromContext(ctx).V(1).Info("Changes in service Detected, Updating...", "patch", string(patchResult.Patch))

		// util.MergePreservingExistingKeys(newService.Labels, storedService.Labels)
		if err := setLastAppliedAndMergeAnnotations(storedService, newService); err != nil {
			log.FromContext(ctx).Error(err, "Unable to patch redis service with comparison object")
			return err
		}
		log.FromContext(ctx).V(1).Info("Syncing Redis service with defined properties")
		return updateService(ctx, cl, namespace, newService)
	}
	log.FromContext(ctx).V(1).Info("Redis service is already in-sync")
	return nil
}

// CreateOrUpdateMetricsService creates a dedicated ClusterIP service exposing only the
// redis-exporter port. This prevents monitoring tools from accidentally scraping the
// Redis data port and triggering false "security attack" logs.
func CreateOrUpdateMetricsService(ctx context.Context, namespace string, serviceName string, selectorLabels map[string]string, ownerDef metav1.OwnerReference, exporterPort int, cl kubernetes.Interface) error {
	serviceLabels := maps.Copy(selectorLabels)
	serviceLabels["app.kubernetes.io/component"] = "metrics"

	annotations := map[string]string{
		"prometheus.io/scrape": "true",
		"prometheus.io/port":   strconv.Itoa(exporterPort),
	}
	objectMeta := generateObjectMetaInformation(serviceName, namespace, serviceLabels, annotations)

	metricsPort := enableMetricsPort(exporterPort)
	service := &corev1.Service{
		TypeMeta:   generateMetaInformation("Service", "v1"),
		ObjectMeta: objectMeta,
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: selectorLabels,
			Ports:    []corev1.ServicePort{*metricsPort},
		},
	}
	AddOwnerRefToObject(service, ownerDef)

	storedService, err := getService(ctx, cl, namespace, serviceName)
	if err != nil {
		if errors.IsNotFound(err) {
			if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(service); err != nil { //nolint:gocritic
				log.FromContext(ctx).Error(err, "Unable to patch metrics service with compare annotations")
			}
			return createService(ctx, cl, namespace, service)
		}
		return err
	}
	return patchService(ctx, storedService, service, namespace, cl)
}

// ReconcileMetricsService creates or updates the metrics Service while the exporter
// is enabled and deletes the owner's metrics Service when the exporter is disabled.
func ReconcileMetricsService(ctx context.Context, namespace string, serviceName string, selectorLabels map[string]string, ownerDef metav1.OwnerReference, exporterPort int, enabled bool, cl kubernetes.Interface) error {
	if enabled {
		return CreateOrUpdateMetricsService(ctx, namespace, serviceName, selectorLabels, ownerDef, exporterPort, cl)
	}
	storedService, err := getService(ctx, cl, namespace, serviceName)
	if errors.IsNotFound(err) {
		log.FromContext(ctx).V(1).Info("Metrics Service is absent", "service", serviceName)
		return nil
	}
	if err != nil {
		return err
	}
	for _, ref := range storedService.OwnerReferences {
		if ownerDef.UID != "" && ref.UID == ownerDef.UID {
			return deleteService(ctx, cl, namespace, serviceName, storedService.UID)
		}
	}
	log.FromContext(ctx).V(1).Info("Skipping metrics Service deletion because ownership does not match", "service", serviceName, "ownerUID", ownerDef.UID)
	return nil
}

func deleteService(ctx context.Context, cl kubernetes.Interface, namespace, serviceName string, uid types.UID) error {
	opts := metav1.DeleteOptions{}
	if uid != "" {
		opts.Preconditions = &metav1.Preconditions{UID: &uid}
	}
	err := cl.CoreV1().Services(namespace).Delete(ctx, serviceName, opts)
	if errors.IsNotFound(err) {
		log.FromContext(ctx).V(1).Info("Redis Service is already absent", "service", serviceName)
		return nil
	}
	if err != nil {
		log.FromContext(ctx).Error(err, "Redis Service deletion failed")
		return err
	}
	log.FromContext(ctx).V(1).Info("Redis Service delete was successful", "service", serviceName)
	return nil
}
