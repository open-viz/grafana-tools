/*
Copyright AppsCode Inc. and Contributors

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

package alertmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"go.openviz.dev/grafana-tools/pkg/detector"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	monitoringv1alpha1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1alpha1"
	core "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/klog/v2"
	apiregistrationv1 "k8s.io/kube-aggregator/pkg/apis/apiregistration/v1"
	"k8s.io/utils/ptr"
	cu "kmodules.xyz/client-go/client"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// v1alpha1.inbox.monitoring.appscode.com       monitoring/inbox-agent
// Grant permission to alertmanager to call webhook

const (
	inboxAPIServiceGroup    = "inbox.monitoring.appscode.com"
	amcfgName               = "alertmanager-config"
	amcfgSelectorLabelKey   = "monitoring.appscode.com/alertmanager-config-generator"
	amcfgSelectorLabelValue = "monitoring-operator"
)

// AlertmanagerReconciler reconciles an Alertmanager object
type AlertmanagerReconciler struct {
	kc         client.Client
	scheme     *runtime.Scheme
	clusterUID string
	d          detector.AlertmanagerDetector
	cfg        monitoringv1alpha1.AlertmanagerConfigSpec
}

func NewReconciler(kc client.Client, clusterUID string, d detector.AlertmanagerDetector, cfg monitoringv1alpha1.AlertmanagerConfigSpec) *AlertmanagerReconciler {
	return &AlertmanagerReconciler{
		kc:         kc,
		scheme:     kc.Scheme(),
		clusterUID: clusterUID,
		d:          d,
		cfg:        cfg,
	}
}

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the Alertmanager object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.16.0/pkg/reconcile
func (r *AlertmanagerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx)

	var am monitoringv1.Alertmanager
	if err := r.kc.Get(ctx, req.NamespacedName, &am); err != nil {
		log.Error(err, "unable to fetch Alertmanager")
		// we'll ignore not-found errors, since they can't be fixed by an immediate
		// requeue (we'll need to wait for a new notification), and we can get them
		// on deleted requests.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if ready, err := r.d.Ready(); !ready {
		return ctrl.Result{}, err
	}

	if am.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}

	apisvc, err := r.GetInboxAPIService(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	autodba, err := r.GetAutoDBAService(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	original := am.DeepCopy()

	if am.Spec.AlertmanagerConfigSelector == nil {
		am.Spec.AlertmanagerConfigSelector = &metav1.LabelSelector{}
	}
	if am.Spec.AlertmanagerConfigSelector.MatchLabels == nil {
		am.Spec.AlertmanagerConfigSelector.MatchLabels = make(map[string]string)
	}
	am.Spec.AlertmanagerConfigSelector.MatchLabels[amcfgSelectorLabelKey] = amcfgSelectorLabelValue
	am.Spec.AlertmanagerConfigMatcherStrategy.Type = monitoringv1.NoneConfigMatcherStrategyType

	if err := r.kc.Patch(ctx, &am, client.MergeFrom(original)); err != nil {
		log.Error(err, "failed to patch Alertmanager")
		return ctrl.Result{}, err
	}

	if err := r.SetupClusterForAlertmanager(ctx, &am, apisvc, autodba); err != nil {
		log.Error(err, "unable to setup Alertmanager config")
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// SetupClusterForAlertmanager sends alerts to AutoDBA when it is installed,
// and to inbox-agent otherwise, so the two never mail the same alert.
func (r *AlertmanagerReconciler) SetupClusterForAlertmanager(ctx context.Context, am *monitoringv1.Alertmanager, apisvc *apiregistrationv1.APIService, autodba *core.Service) error {
	cr := monitoringv1alpha1.AlertmanagerConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      amcfgName,
			Namespace: am.Namespace,
		},
	}

	var amcfgSpec monitoringv1alpha1.AlertmanagerConfigSpec
	r.cfg.DeepCopyInto(&amcfgSpec)

	if err := validateConfig(amcfgSpec); err != nil {
		return err
	}

	receiver := &amcfgSpec.Receivers[0]
	if autodba != nil {
		wh, err := r.autodbaWebhook(ctx, am.Namespace, autodba)
		if err != nil {
			return err
		}
		receiver.WebhookConfigs = append(receiver.WebhookConfigs, *wh)
	} else if err := r.deleteAutoDBAToken(ctx, am.Namespace); err != nil {
		return err
	} else if apisvc != nil {
		receiver.WebhookConfigs = append(receiver.WebhookConfigs, monitoringv1alpha1.WebhookConfig{
			SendResolved: ptr.To(true),
			URL:          ptr.To(fmt.Sprintf("https://%s.%s.svc:443/alerts", apisvc.Spec.Service.Name, apisvc.Spec.Service.Namespace)),
			HTTPConfig: &monitoringv1alpha1.HTTPConfig{
				TLSConfig: &monitoringv1.SafeTLSConfig{
					InsecureSkipVerify: ptr.To(true),
				},
			},
			MaxAlerts: 0,
		})
	}

	if len(receiver.EmailConfigs) == 0 && len(receiver.WebhookConfigs) == 0 {
		klog.Info("No valid email or webhook configuration found, deleting AlertmanagerConfig if exists")
		return r.deleteConfig(ctx, cr.Namespace, cr.Name)
	}

	watchdogRoute, err := json.Marshal(monitoringv1alpha1.Route{
		Receiver: receiver.Name,
		Matchers: []monitoringv1alpha1.Matcher{
			{Name: "alertname", Value: "Watchdog", MatchType: monitoringv1alpha1.MatchEqual},
		},
		RepeatInterval: "24h",
	})
	if err != nil {
		return err
	}

	crvt, err := cu.CreateOrPatch(ctx, r.kc, &cr, func(in client.Object, createOp bool) client.Object {
		obj := in.(*monitoringv1alpha1.AlertmanagerConfig)

		if obj.Labels == nil {
			obj.Labels = make(map[string]string)
		}
		obj.Labels[amcfgSelectorLabelKey] = amcfgSelectorLabelValue
		obj.Spec.Receivers = []monitoringv1alpha1.Receiver{*receiver}

		obj.Spec.Route = &monitoringv1alpha1.Route{
			GroupBy:        []string{"alertname", "app", "app_namespace", "job", "k8s_kind"},
			GroupWait:      "10s",
			GroupInterval:  "1m",
			Receiver:       receiver.Name,
			RepeatInterval: "1h",
			Continue:       true,
			Routes:         []apiextensionsv1.JSON{{Raw: watchdogRoute}},
		}

		return obj
	})
	if err != nil {
		return err
	}
	klog.Infof("%s AlertmanagerConfig %s", crvt, cr.Name)

	return nil
}

func validateConfig(spec monitoringv1alpha1.AlertmanagerConfigSpec) error {
	if len(spec.Receivers) != 1 {
		return fmt.Errorf("exactly one receiver is required")
	}
	if spec.Route != nil {
		return fmt.Errorf("alertmanager config route is managed by the controller")
	}

	var errs []error
	r := spec.Receivers[0]
	if r.Name == "" {
		errs = append(errs, fmt.Errorf("receiver name must be specified"))
	}

	for i, cfg := range r.EmailConfigs {
		if cfg.To == "" || cfg.From == "" || cfg.Smarthost == "" || cfg.AuthPassword == nil || cfg.AuthPassword.Name == "" || cfg.AuthPassword.Key == "" {
			errs = append(errs, fmt.Errorf("emailConfigs[%d] requires to, from, smarthost, and authPassword.name/key", i))
		}
	}
	for i, cfg := range r.WebhookConfigs {
		if cfg.URL == nil && cfg.URLSecret == nil {
			errs = append(errs, fmt.Errorf("webhookConfigs[%d] requires url or urlSecret", i))
		}
		if cfg.URLSecret != nil && (cfg.URLSecret.Name == "" || cfg.URLSecret.Key == "") {
			errs = append(errs, fmt.Errorf("webhookConfigs[%d].urlSecret requires name and key", i))
		}
	}

	return errors.Join(errs...)
}

func (r *AlertmanagerReconciler) deleteConfig(ctx context.Context, namespace, name string) error {
	obj := &monitoringv1alpha1.AlertmanagerConfig{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	return client.IgnoreNotFound(r.kc.Delete(ctx, obj))
}

func (r *AlertmanagerReconciler) GetInboxAPIService(ctx context.Context) (*apiregistrationv1.APIService, error) {
	var list apiregistrationv1.APIServiceList
	err := r.kc.List(ctx, &list)
	if err != nil {
		return nil, err
	}
	for _, apisvc := range list.Items {
		if apisvc.Spec.Group == inboxAPIServiceGroup {
			return &apisvc, nil
		}
	}
	return nil, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *AlertmanagerReconciler) SetupWithManager(mgr ctrl.Manager) error {
	stateHandler := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, a client.Object) []reconcile.Request {
		var amList monitoringv1.AlertmanagerList
		err := r.kc.List(ctx, &amList)
		if err != nil {
			return nil
		}

		var req []reconcile.Request
		for _, am := range amList.Items {
			req = append(req, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&am)})
		}
		return req
	})

	return ctrl.NewControllerManagedBy(mgr).
		For(&monitoringv1.Alertmanager{}).
		Watches(&apiregistrationv1.APIService{}, stateHandler, builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			apisvc := obj.(*apiregistrationv1.APIService)
			return apisvc.Spec.Group == inboxAPIServiceGroup
		}))).
		Watches(&core.Service{}, stateHandler, builder.WithPredicates(predicate.NewPredicateFuncs(isAutoDBAReceiver))).
		Complete(r)
}
