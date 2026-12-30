/*
Copyright 2026.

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

package v1alpha1

import (
	"context"
	"time"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	impdevv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
)

// ImpVMWebhook implements defaulting and validation for ImpVM.
type ImpVMWebhook struct {
	// Client is used to resolve RestartPolicy from referenced ImpVMTemplate and ImpVMClass.
	// May be nil in unit tests that do not exercise mergeRestartPolicy.
	Client client.Client
}

var (
	_ admission.Defaulter[*impdevv1alpha1.ImpVM] = &ImpVMWebhook{}
	_ admission.Validator[*impdevv1alpha1.ImpVM] = &ImpVMWebhook{}
)

// Default implements admission.Defaulter[*impdevv1alpha1.ImpVM].
func (w *ImpVMWebhook) Default(ctx context.Context, vm *impdevv1alpha1.ImpVM) error {
	if vm.Spec.Lifecycle == "" {
		vm.Spec.Lifecycle = impdevv1alpha1.VMLifecycleEphemeral
	}
	w.mergeExpireAfter(ctx, vm)
	w.mergeRestartPolicy(ctx, vm)
	return nil
}

// mergeExpireAfter resolves VM expiration defaults from template into VM spec.
// VM-level value wins. Class has no expiration field.
func (w *ImpVMWebhook) mergeExpireAfter(ctx context.Context, vm *impdevv1alpha1.ImpVM) {
	if vm.Spec.ExpireAfter != nil || vm.Spec.TemplateRef == nil || w.Client == nil {
		return
	}
	tpl := &impdevv1alpha1.ImpVMTemplate{}
	if err := w.Client.Get(ctx, client.ObjectKey{
		Namespace: vm.Namespace, Name: vm.Spec.TemplateRef.Name,
	}, tpl); err != nil {
		return
	}
	if tpl.Spec.ExpireAfter != nil {
		d := *tpl.Spec.ExpireAfter
		vm.Spec.ExpireAfter = &d
	}
}

// mergeRestartPolicy resolves the restart policy inheritance chain (class → template → VM).
// The most specific non-nil policy wins. Result is written to vm.Spec.RestartPolicy.
// If no policy is set anywhere in the chain, Spec.RestartPolicy remains nil.
// A nil Client is a no-op (tests that do not exercise this path may omit the client).
func (w *ImpVMWebhook) mergeRestartPolicy(ctx context.Context, vm *impdevv1alpha1.ImpVM) {
	// VM-level wins outright — nothing to resolve.
	if vm.Spec.RestartPolicy != nil {
		return
	}

	if w.Client == nil {
		return
	}

	if vm.Spec.TemplateRef != nil {
		tpl := &impdevv1alpha1.ImpVMTemplate{}
		if err := w.Client.Get(ctx, client.ObjectKey{
			Namespace: vm.Namespace, Name: vm.Spec.TemplateRef.Name,
		}, tpl); err != nil {
			return
		}

		// Template-level wins over class.
		if tpl.Spec.RestartPolicy != nil {
			vm.Spec.RestartPolicy = tpl.Spec.RestartPolicy.DeepCopy()
			return
		}

		// Fall through to class via template.
		cls := &impdevv1alpha1.ImpVMClass{}
		if err := w.Client.Get(ctx, client.ObjectKey{Name: tpl.Spec.ClassRef.Name}, cls); err == nil {
			vm.Spec.RestartPolicy = cls.Spec.RestartPolicy.DeepCopy()
		}
		return
	}

	// Direct classRef (no template).
	if vm.Spec.ClassRef != nil {
		cls := &impdevv1alpha1.ImpVMClass{}
		if err := w.Client.Get(ctx, client.ObjectKey{Name: vm.Spec.ClassRef.Name}, cls); err == nil {
			vm.Spec.RestartPolicy = cls.Spec.RestartPolicy.DeepCopy()
		}
	}
}

// ValidateCreate implements admission.Validator[*impdevv1alpha1.ImpVM].
func (w *ImpVMWebhook) ValidateCreate(_ context.Context, vm *impdevv1alpha1.ImpVM) (admission.Warnings, error) {
	return scaleToZeroWarnings(vm), validateImpVM(vm).ToAggregate()
}

// ValidateUpdate implements admission.Validator[*impdevv1alpha1.ImpVM].
func (w *ImpVMWebhook) ValidateUpdate(_ context.Context, oldVM, newVM *impdevv1alpha1.ImpVM) (admission.Warnings, error) {
	errs := validateImpVM(newVM)

	// The generation is part of the live runtime's admission. Changing it
	// between the grant and the status acknowledgement can strand a slot.
	if oldVM.Status.Phase == impdevv1alpha1.VMPhaseResuming && !apiequality.Semantic.DeepEqual(oldVM.Spec, newVM.Spec) {
		errs = append(errs, field.Forbidden(field.NewPath("spec"), "retry spec changes after the current restore finishes"))
	}

	if oldVM.Spec.NodeName != "" && newVM.Spec.NodeName != oldVM.Spec.NodeName {
		errs = append(errs, field.Forbidden(
			field.NewPath("spec", "nodeName"),
			"nodeName is immutable once set",
		))
	}

	return scaleToZeroWarnings(newVM), errs.ToAggregate()
}

// scaleToZeroWarnings warns that ScaleToZero is experimental: its wake-on-traffic
// path has not yet been validated on real hardware.
func scaleToZeroWarnings(vm *impdevv1alpha1.ImpVM) admission.Warnings {
	if vm.Spec.DesiredState == impdevv1alpha1.VMDesiredStateScaleToZero {
		return admission.Warnings{
			"desiredState=ScaleToZero is experimental: the wake-on-traffic path is not yet hardware-validated and requires the agent's IMP_SCALE_TO_ZERO opt-in",
		}
	}
	return nil
}

// ValidateDelete implements admission.Validator[*impdevv1alpha1.ImpVM].
func (w *ImpVMWebhook) ValidateDelete(_ context.Context, _ *impdevv1alpha1.ImpVM) (admission.Warnings, error) {
	return nil, nil
}

// validateImpVM checks the spec invariants shared by create and update.
func validateImpVM(vm *impdevv1alpha1.ImpVM) field.ErrorList {
	var errs field.ErrorList

	hasTemplate := vm.Spec.TemplateRef != nil
	hasClass := vm.Spec.ClassRef != nil

	switch {
	case hasTemplate && hasClass:
		errs = append(errs, field.Invalid(
			field.NewPath("spec", "classRef"),
			vm.Spec.ClassRef,
			"classRef and templateRef are mutually exclusive",
		))
	case !hasTemplate && !hasClass:
		errs = append(errs, field.Required(
			field.NewPath("spec", "classRef"),
			"exactly one of classRef or templateRef must be set",
		))
	case hasClass && !hasTemplate && vm.Spec.Image == "":
		errs = append(errs, field.Required(
			field.NewPath("spec", "image"),
			"image is required when classRef is set without templateRef",
		))
	}

	if vm.Spec.ExpireAfter != nil {
		d := vm.Spec.ExpireAfter.Duration
		if d < 0 || (d > 0 && d < 60*time.Second) {
			errs = append(errs, field.Invalid(
				field.NewPath("spec", "expireAfter"),
				d.String(),
				"expireAfter must be 0 (disabled) or at least 60s",
			))
		}
	}

	// idleTimeout gates ScaleToZero auto-suspend; too small a value thrashes
	// against the resume latency, so floor it at 10s.
	if vm.Spec.IdleTimeout != nil && vm.Spec.IdleTimeout.Duration < 10*time.Second {
		errs = append(errs, field.Invalid(
			field.NewPath("spec", "idleTimeout"),
			vm.Spec.IdleTimeout.Duration.String(),
			"idleTimeout must be at least 10s",
		))
	}

	return errs
}
