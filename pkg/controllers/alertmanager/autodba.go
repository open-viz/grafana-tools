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
	"fmt"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	monitoringv1alpha1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1alpha1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	cu "kmodules.xyz/client-go/client"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// An AutoDBA install marks its controller Service with autodbaReceiverLabelKey.
// When the Service names a token Secret, alerts are sent with that token.
const (
	autodbaReceiverLabelKey   = "autodba.opscenter.dev/alert-receiver"
	autodbaTokenSecretAnnoKey = "autodba.opscenter.dev/alert-token-secret"
	autodbaTokenKey           = "alert-token"
	autodbaAlertsPath         = "/v1/alerts"
	autodbaTokenCopyName      = "autodba-alert-token"
)

func isAutoDBAReceiver(obj client.Object) bool {
	return obj.GetLabels()[autodbaReceiverLabelKey] == "true"
}

func (r *AlertmanagerReconciler) GetAutoDBAService(ctx context.Context) (*core.Service, error) {
	var list core.ServiceList
	if err := r.kc.List(ctx, &list, client.MatchingLabels{autodbaReceiverLabelKey: "true"}); err != nil {
		return nil, err
	}
	if len(list.Items) == 0 {
		return nil, nil
	}
	return &list.Items[0], nil
}

// autodbaWebhook points Alertmanager at AutoDBA. The token Secret is copied
// into the Alertmanager namespace, since AlertmanagerConfig can only read
// Secrets from its own namespace.
func (r *AlertmanagerReconciler) autodbaWebhook(ctx context.Context, namespace string, svc *core.Service) (*monitoringv1alpha1.WebhookConfig, error) {
	if len(svc.Spec.Ports) == 0 {
		return nil, fmt.Errorf("AutoDBA service %s/%s has no ports", svc.Namespace, svc.Name)
	}
	port := svc.Spec.Ports[0].Port
	for _, p := range svc.Spec.Ports {
		if p.Name == "http" {
			port = p.Port
			break
		}
	}
	wh := &monitoringv1alpha1.WebhookConfig{
		SendResolved: ptr.To(true),
		URL:          ptr.To(fmt.Sprintf("http://%s.%s.svc:%d%s", svc.Name, svc.Namespace, port, autodbaAlertsPath)),
	}

	secretName := svc.Annotations[autodbaTokenSecretAnnoKey]
	if secretName == "" {
		return wh, r.deleteAutoDBAToken(ctx, namespace)
	}
	var src core.Secret
	if err := r.kc.Get(ctx, client.ObjectKey{Namespace: svc.Namespace, Name: secretName}, &src); err != nil {
		return nil, fmt.Errorf("get AutoDBA token secret %s/%s: %w", svc.Namespace, secretName, err)
	}
	token := src.Data[autodbaTokenKey]
	if len(token) == 0 {
		return wh, r.deleteAutoDBAToken(ctx, namespace)
	}

	dst := core.Secret{ObjectMeta: metav1.ObjectMeta{Name: autodbaTokenCopyName, Namespace: namespace}}
	if _, err := cu.CreateOrPatch(ctx, r.kc, &dst, func(in client.Object, createOp bool) client.Object {
		obj := in.(*core.Secret)
		if obj.Labels == nil {
			obj.Labels = make(map[string]string)
		}
		obj.Labels[amcfgSelectorLabelKey] = amcfgSelectorLabelValue
		obj.Type = core.SecretTypeOpaque
		obj.Data = map[string][]byte{autodbaTokenKey: token}
		return obj
	}); err != nil {
		return nil, err
	}

	wh.HTTPConfig = &monitoringv1alpha1.HTTPConfig{
		Authorization: &monitoringv1.SafeAuthorization{
			Type: "Bearer",
			Credentials: &core.SecretKeySelector{
				LocalObjectReference: core.LocalObjectReference{Name: autodbaTokenCopyName},
				Key:                  autodbaTokenKey,
			},
		},
	}
	return wh, nil
}

func (r *AlertmanagerReconciler) deleteAutoDBAToken(ctx context.Context, namespace string) error {
	obj := &core.Secret{ObjectMeta: metav1.ObjectMeta{Name: autodbaTokenCopyName, Namespace: namespace}}
	return client.IgnoreNotFound(r.kc.Delete(ctx, obj))
}
