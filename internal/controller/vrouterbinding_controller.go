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

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vrouterv1 "github.com/tjjh89017/vrouter-operator/api/v1"
	vrotemplate "github.com/tjjh89017/vrouter-operator/internal/template"
)

// ReasonRolloutInProgress is the Ready=False condition reason set while the
// serial walk of mode FixedInterval or WaitForApplied is between its first
// write and completion.
const ReasonRolloutInProgress = "RolloutInProgress"

// ReasonRolloutHalted is the Ready=False condition reason set when the walk
// writes nothing more: in mode WaitForApplied because a generated
// VRouterConfig is Failed for its current generation or is in target
// conflict, and in mode FixedInterval because waitInterval is not positive.
const ReasonRolloutHalted = "RolloutHalted"

// VRouterBindingReconciler reconciles a VRouterBinding object.
type VRouterBindingReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Now returns the current time; overridable in tests to fast-forward the
	// rollout walk's time gates without sleeping. Defaults to time.Now.
	Now func() time.Time
}

// now returns r.Now() when set, else time.Now(). Rollout gating always reads
// time through this method so tests can inject a clock.
func (r *VRouterBindingReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// defaultPollInterval is the CRD default of spec.rollout.pollInterval.
const defaultPollInterval = 10 * time.Second

// pollInterval returns spec.rollout.pollInterval, or defaultPollInterval
// when it is not positive. A pollInterval of 0s would make the wait for an
// Applied frontier zero, so the walk would write the next target at once,
// and a requeue after 0s is no requeue at all. The CRD default applies only
// when the field is absent, and the webhook that refuses a negative value
// can be off.
func pollInterval(rollout *vrouterv1.RolloutSpec) time.Duration {
	if rollout == nil || rollout.PollInterval.Duration <= 0 {
		return defaultPollInterval
	}
	return rollout.PollInterval.Duration
}

// +kubebuilder:rbac:groups=vrouter.kojuro.date,resources=vrouterbindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=vrouter.kojuro.date,resources=vrouterbindings/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=vrouter.kojuro.date,resources=vrouterbindings/finalizers,verbs=update
// +kubebuilder:rbac:groups=vrouter.kojuro.date,resources=vroutertemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=vrouter.kojuro.date,resources=vroutertargets,verbs=get;list;watch
// +kubebuilder:rbac:groups=vrouter.kojuro.date,resources=vrouterparams,verbs=get;list;watch
// +kubebuilder:rbac:groups=vrouter.kojuro.date,resources=vrouterconfigs,verbs=get;list;watch;create;update;patch;delete

func (r *VRouterBindingReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var binding vrouterv1.VRouterBinding
	if err := r.Get(ctx, req.NamespacedName, &binding); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !binding.DeletionTimestamp.IsZero() {
		return r.onDelete(ctx, req, &binding)
	}

	if !controllerutil.ContainsFinalizer(&binding, vrouterv1.FinalizerName) {
		controllerutil.AddFinalizer(&binding, vrouterv1.FinalizerName)
		if err := writeObject(ctx, r.Client, &binding, "add finalizer"); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: time.Millisecond}, nil
	}

	return r.onChange(ctx, req, &binding)
}

func (r *VRouterBindingReconciler) onDelete(ctx context.Context, _ ctrl.Request, binding *vrouterv1.VRouterBinding) (ctrl.Result, error) {
	controllerutil.RemoveFinalizer(binding, vrouterv1.FinalizerName)
	return ctrl.Result{}, writeObject(ctx, r.Client, binding, "remove finalizer")
}

// setReadyCondition writes the Ready condition into the binding status, as
// read in this reconcile. A condition that is already there as given is not
// written again: a poll that finds nothing new makes no request. It returns
// the write error (matching stampRolloutFrontier's convention) rather than
// swallowing it: a caller on a terminal path with no other scheduled requeue
// (a rollout-completion True, for instance) must propagate this error so
// controller-runtime retries with backoff -- otherwise a failed write (a
// conflict, an apiserver hiccup) leaves Ready stuck False/RolloutInProgress
// forever despite the rollout having actually completed. Callers that
// already have a more specific error to return (the ReconcileError paths)
// should ignore this one rather than mask it; callers paired with an
// explicit RequeueAfter may also ignore it since the scheduled requeue
// re-attempts regardless. The Ready condition is decided again from the
// cache on every reconcile, so a conflict drops the write.
func (r *VRouterBindingReconciler) setReadyCondition(ctx context.Context, binding *vrouterv1.VRouterBinding, status metav1.ConditionStatus, reason, message string) error {
	if !meta.SetStatusCondition(&binding.Status.Conditions, metav1.Condition{
		Type:               vrouterv1.ConditionReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: binding.Generation,
	}) {
		return nil
	}
	return writeStatus(ctx, r.Client, binding, "set Ready "+string(status)+" "+reason)
}

// effectiveTemplateRefs returns the merged template ref list: templateRef (if set) prepended to templateRefs.
func effectiveTemplateRefs(binding *vrouterv1.VRouterBinding) []vrouterv1.NameRef {
	var refs []vrouterv1.NameRef
	if binding.Spec.TemplateRef != nil { //nolint:staticcheck // backward compat
		refs = append(refs, *binding.Spec.TemplateRef) //nolint:staticcheck // backward compat
	}
	refs = append(refs, binding.Spec.TemplateRefs...)
	return refs
}

// bindingRef is one reference of a binding, with the spec field that holds
// it and the kind it names.
type bindingRef struct {
	field string
	kind  string
	ref   vrouterv1.NameRef
}

// templateReferences returns the template references of binding in render
// order: the deprecated templateRef first, then templateRefs.
func templateReferences(binding *vrouterv1.VRouterBinding) []bindingRef {
	var refs []bindingRef
	if binding.Spec.TemplateRef != nil { //nolint:staticcheck // backward compat
		refs = append(refs, bindingRef{"templateRef", "VRouterTemplate", *binding.Spec.TemplateRef}) //nolint:staticcheck // backward compat
	}
	for i, ref := range binding.Spec.TemplateRefs {
		refs = append(refs, bindingRef{fmt.Sprintf("templateRefs[%d]", i), "VRouterTemplate", ref})
	}
	return refs
}

func paramsReferences(binding *vrouterv1.VRouterBinding) []bindingRef {
	refs := make([]bindingRef, 0, len(binding.Spec.ParamsRefs))
	for i, ref := range binding.Spec.ParamsRefs {
		refs = append(refs, bindingRef{fmt.Sprintf("paramsRefs[%d]", i), "VRouterParams", ref})
	}
	return refs
}

func targetReferences(binding *vrouterv1.VRouterBinding) []bindingRef {
	refs := make([]bindingRef, 0, len(binding.Spec.TargetRefs))
	for i, ref := range binding.Spec.TargetRefs {
		refs = append(refs, bindingRef{fmt.Sprintf("targetRefs[%d]", i), "VRouterTarget", ref})
	}
	return refs
}

// bindingReferences returns every template, params and target reference of
// binding, in the order renderAll reads them.
func bindingReferences(binding *vrouterv1.VRouterBinding) []bindingRef {
	refs := templateReferences(binding)
	refs = append(refs, paramsReferences(binding)...)
	return append(refs, targetReferences(binding)...)
}

// referenceError is a reference of the binding that the controller cannot
// use: it names another namespace, or its object does not exist. The
// binding reports it as Ready=False, reason UnresolvedReference, and writes
// no VRouterConfig.
type referenceError struct {
	message string
}

func (e *referenceError) Error() string { return e.message }

// checkSameNamespace refuses a reference that names another namespace than
// the binding's own. The generated VRouterConfig lives in the binding's
// namespace and its targetRef carries the target name only, so a config
// rendered for a target of another namespace would apply to the target of
// the same name in the binding's namespace. A tenant could also read the
// templates and params of another namespace. The admission webhook refuses
// such a reference too, but it can be off, and an object can be older than
// that rule.
func checkSameNamespace(binding *vrouterv1.VRouterBinding) error {
	for _, r := range bindingReferences(binding) {
		if r.ref.Namespace != "" && r.ref.Namespace != binding.Namespace {
			return &referenceError{message: fmt.Sprintf(
				"%s names %s %q in namespace %q; a VRouterBinding can reference objects only in its own namespace %q",
				r.field, r.kind, r.ref.Name, r.ref.Namespace, binding.Namespace)}
		}
	}
	return nil
}

// getReference reads the object of ref in namespace ns from the cache. A
// missing object is a referenceError: the binding must not apply some of
// its targets and leave the others, so nothing is written until the object
// exists. Its create event queues the binding again through the watch on
// its kind, so the reconcile returns no error and no backoff loop runs.
func (r *VRouterBindingReconciler) getReference(ctx context.Context, ns string, ref bindingRef, obj client.Object) error {
	err := r.Get(ctx, client.ObjectKey{Name: ref.ref.Name, Namespace: ns}, obj)
	if apierrors.IsNotFound(err) {
		return &referenceError{message: fmt.Sprintf("%s names %s %q, which does not exist in namespace %q",
			ref.field, ref.kind, ref.ref.Name, ns)}
	}
	if err != nil {
		return fmt.Errorf("get %s %q (namespace %q): %w", ref.kind, ref.ref.Name, ns, err)
	}
	return nil
}

// desiredConfig is the fully-rendered VRouterConfig for one target, produced
// by renderAll before any writes happen.
type desiredConfig struct {
	// Name is the generated VRouterConfig's name (<binding>.<target>).
	Name string
	// Target is the targetRef this config was rendered for.
	Target vrouterv1.NameRef
	// Spec is the VRouterConfig spec to write.
	Spec vrouterv1.VRouterConfigSpec
}

// generatedConfigName returns the name of the VRouterConfig that the
// binding named bindingName generates for the target named targetName.
func generatedConfigName(bindingName, targetName string) string {
	return bindingName + "." + targetName
}

// renderAll resolves templates, paramsRefs, and targets, then renders one
// desired VRouterConfig per targetRef, in targetRefs order. It performs no
// writes; callers create/update VRouterConfigs from the returned slice.
func (r *VRouterBindingReconciler) renderAll(ctx context.Context, binding *vrouterv1.VRouterBinding) ([]desiredConfig, error) {
	if err := checkSameNamespace(binding); err != nil {
		return nil, err
	}
	// Every reference is now in the binding's namespace.
	ns := binding.Namespace

	// Step 1: fetch all templates in order.
	templateRefs := templateReferences(binding)
	templates := make([]vrouterv1.VRouterTemplate, 0, len(templateRefs))
	for _, ref := range templateRefs {
		var tmpl vrouterv1.VRouterTemplate
		if err := r.getReference(ctx, ns, ref, &tmpl); err != nil {
			return nil, err
		}
		templates = append(templates, tmpl)
	}

	// Step 1b: fetch all VRouterParams in order (paramsRefs, lowest-priority
	// params layer; see MergeParamsLayers below).
	paramsRefsJSON := make([]apiextensionsv1.JSON, 0, len(binding.Spec.ParamsRefs))
	for _, ref := range paramsReferences(binding) {
		var params vrouterv1.VRouterParams
		if err := r.getReference(ctx, ns, ref, &params); err != nil {
			return nil, err
		}
		paramsRefsJSON = append(paramsRefsJSON, params.Spec.Params)
	}

	// Step 2: resolve targets and render one VRouterConfig per target.
	desired := make([]desiredConfig, 0, len(binding.Spec.TargetRefs))
	// All rendered texts are kept until the writes, so one budget bounds
	// their sum for this reconcile.
	var budget vrotemplate.Budget
	for _, tref := range targetReferences(binding) {
		ref := tref.ref
		var target vrouterv1.VRouterTarget
		if err := r.getReference(ctx, ns, tref, &target); err != nil {
			return nil, err
		}

		// Step 3: merge params — paramsRefs (list order) overridden by
		// binding.Params, overridden by target.Params (highest priority).
		paramsLayers := make([]apiextensionsv1.JSON, 0, len(paramsRefsJSON)+2)
		paramsLayers = append(paramsLayers, paramsRefsJSON...)
		paramsLayers = append(paramsLayers, binding.Spec.Params, target.Spec.Params)
		params, err := vrotemplate.MergeParamsLayers(paramsLayers...)
		if err != nil {
			return nil, fmt.Errorf("merge params for target %q: %w", ref.Name, err)
		}

		// Step 4: render and concatenate config/commands from all templates in order.
		var configParts, commandParts []string
		for i, tmpl := range templates {
			if tmpl.Spec.Config != "" {
				rendered, err := budget.Render(tmpl.Spec.Config, params)
				if err != nil {
					return nil, fmt.Errorf("render config from template[%d] %q for target %q: %w", i, templateRefs[i].ref.Name, ref.Name, err)
				}
				configParts = append(configParts, rendered)
			}
			if tmpl.Spec.Commands != "" {
				rendered, err := budget.Render(tmpl.Spec.Commands, params)
				if err != nil {
					return nil, fmt.Errorf("render commands from template[%d] %q for target %q: %w", i, templateRefs[i].ref.Name, ref.Name, err)
				}
				commandParts = append(commandParts, rendered)
			}
		}

		desired = append(desired, desiredConfig{
			Name:   generatedConfigName(binding.Name, ref.Name),
			Target: ref,
			Spec: vrouterv1.VRouterConfigSpec{
				TargetRef: vrouterv1.NameRef{Name: ref.Name},
				Save:      binding.Spec.Save,
				Config:    strings.Join(configParts, "\n"),
				Commands:  strings.Join(commandParts, "\n"),
			},
		})
	}

	return desired, nil
}

// cleanupOrphans deletes the VRouterConfigs of the binding's namespace that
// carry the binding label of this binding, that the binding controls or may
// take over (mayWrite), and that are no longer in the desired set. The label
// only narrows the list: a user can copy it onto a config of their own, and
// such a config is left alone. Deleting a VRouterConfig only removes the K8s
// object (its onDelete just drops the finalizer) and never triggers a commit
// on the router, so this is safe to run every reconcile, independent of
// rollout mode or progress.
func (r *VRouterBindingReconciler) cleanupOrphans(ctx context.Context, binding *vrouterv1.VRouterBinding, desired []desiredConfig) error {
	log := logf.FromContext(ctx)

	desiredNames := make(map[string]bool, len(desired))
	for _, d := range desired {
		desiredNames[d.Name] = true
	}

	var existing vrouterv1.VRouterConfigList
	if err := r.List(ctx, &existing,
		client.InNamespace(binding.Namespace),
		client.MatchingLabels{vrouterv1.LabelBinding: binding.Name},
	); err != nil {
		return fmt.Errorf("list VRouterConfigs: %w", err)
	}
	for i := range existing.Items {
		if !desiredNames[existing.Items[i].Name] && mayWrite(binding, &existing.Items[i]) {
			if err := r.Delete(ctx, &existing.Items[i]); err != nil {
				return fmt.Errorf("delete orphan VRouterConfig %q: %w", existing.Items[i].Name, err)
			}
			log.Info("deleted orphan VRouterConfig", "name", existing.Items[i].Name)
		}
	}
	return nil
}

// createOrUpdateAll writes every desired VRouterConfig in one pass. This is
// the write step for RolloutModeDisabled only — see the mode dispatch
// comment in onChange. A config that the binding does not control is
// skipped and the other configs are still written, as a config in target
// conflict does not stop the others either. The message of the first
// skipped config is returned for the Ready condition, or "" when none was
// skipped.
func (r *VRouterBindingReconciler) createOrUpdateAll(ctx context.Context, binding *vrouterv1.VRouterBinding, desired []desiredConfig) (string, error) {
	var notControlled string
	for _, d := range desired {
		err := r.createOrUpdateOne(ctx, binding, d)
		var ncErr *configNotControlledError
		if errors.As(err, &ncErr) {
			if notControlled == "" {
				notControlled = ncErr.message
			}
			continue
		}
		if err != nil {
			return "", err
		}
	}
	return notControlled, nil
}

// configNotControlledError reports that a VRouterConfig with a desired name
// exists and that the binding is not its controller, so the binding writes
// nothing to it.
type configNotControlledError struct {
	message string
}

func (e *configNotControlledError) Error() string { return e.message }

// mayWrite reports whether the binding may write or delete cfg, an existing
// VRouterConfig with a name that the binding generates: the binding controls
// it by UID, or it may take it over.
func mayWrite(binding *vrouterv1.VRouterBinding, cfg *vrouterv1.VRouterConfig) bool {
	return metav1.IsControlledBy(cfg, binding) || mayTakeOver(binding, cfg)
}

// mayTakeOver reports whether the binding may make itself the controller of
// cfg, which it does not control.
//
// A config controlled by a VRouterBinding of the same name and another UID
// is taken over. Two bindings with one name cannot exist in a namespace at
// the same time, so that reference always names a binding that is gone (the
// binding was deleted and created again, or restored from a backup), and a
// takeover cannot take the config from a live owner. Without the takeover
// the garbage collector deletes the config and the binding creates it again,
// which is one more apply on the router. The garbage collector deletes with
// a resourceVersion precondition and classifies the owners again when the
// owner references changed, so the race ends in the takeover or in a delete
// and a new create, never in a lost config. A config that is being deleted
// is not taken over: its delete event queues the binding, which creates it
// again.
func mayTakeOver(binding *vrouterv1.VRouterBinding, cfg *vrouterv1.VRouterConfig) bool {
	if !cfg.DeletionTimestamp.IsZero() {
		return false
	}
	owner := metav1.GetControllerOf(cfg)
	if owner == nil {
		return takeOverConfigWithoutController(binding, cfg)
	}
	return isBindingNamed(owner, binding.Name)
}

// takeOverConfigWithoutController holds the decision for a config with a
// generated name of the binding and no controller owner reference: a config
// that a user made or copied, or one that `kubectl delete --cascade=orphan`
// of an earlier binding of the same name left behind. Such a config is not
// taken over; the binding reports it, and the user deletes it or sets the
// controller owner reference.
func takeOverConfigWithoutController(_ *vrouterv1.VRouterBinding, _ *vrouterv1.VRouterConfig) bool {
	return false
}

// isBinding reports whether owner names a VRouterBinding.
func isBinding(owner *metav1.OwnerReference) bool {
	return owner.Kind == "VRouterBinding" && strings.HasPrefix(owner.APIVersion, vrouterv1.GroupVersion.Group+"/")
}

// isBindingNamed reports whether owner names a VRouterBinding called name.
func isBindingNamed(owner *metav1.OwnerReference, name string) bool {
	return isBinding(owner) && owner.Name == name
}

// checkControlled returns a configNotControlledError when cfg exists and the
// binding may not write it (mayWrite). SetControllerReference alone compares
// the owner by group, kind and name only, so the rule is checked here first.
func checkControlled(binding *vrouterv1.VRouterBinding, cfg *vrouterv1.VRouterConfig) error {
	if cfg == nil || mayWrite(binding, cfg) {
		return nil
	}
	return &configNotControlledError{message: notControlledMessage(binding, cfg)}
}

// notControlledMessage says why the binding does not write cfg and what the
// user can do.
func notControlledMessage(binding *vrouterv1.VRouterBinding, cfg *vrouterv1.VRouterConfig) string {
	head := fmt.Sprintf("VRouterConfig %q exists and is not controlled by this VRouterBinding", cfg.Name)
	owner := metav1.GetControllerOf(cfg)
	switch {
	case !cfg.DeletionTimestamp.IsZero():
		return head + ": it is being deleted. The binding creates its own config when it is gone"
	case owner == nil:
		return fmt.Sprintf("%s: it has no controller owner reference. The binding does not change it. "+
			"Delete it, and the binding creates it again (the router gets one apply); or set its controller "+
			"owner reference to this binding (apiVersion %s, kind VRouterBinding, name %s, uid %s, "+
			"controller true), and the binding takes it over without an apply",
			head, vrouterv1.GroupVersion.String(), binding.Name, binding.UID)
	case isBinding(owner):
		return fmt.Sprintf("%s: it is controlled by VRouterBinding %q, which generates the same name. "+
			"The binding does not change it. Rename one of the two bindings; "+
			"deleting the config only lets both bindings race for it", head, owner.Name)
	default:
		return fmt.Sprintf("%s: it is controlled by %s %q. The binding does not change it. "+
			"Delete it, or remove the label %s from it and create it again under another name",
			head, owner.Kind, owner.Name, vrouterv1.LabelBinding)
	}
}

// alreadyCreatedMessage reports a create that failed because another writer
// created the config after the cache was read.
func alreadyCreatedMessage(name string) string {
	return fmt.Sprintf("VRouterConfig %q was created by another writer while this VRouterBinding created it. "+
		"The binding checks its controller again when the create event of that config arrives", name)
}

// createOrUpdateOne writes a single desired VRouterConfig. Shared by the
// one-pass write (createOrUpdateAll) and the rollout walk, which writes at
// most one config per reconcile. It returns a configNotControlledError, and
// writes nothing, when the config exists and this binding may not write it;
// the check uses the copy that the update would carry, so the update fails on
// a conflict if the config changed since. A create that fails because the
// config exists is the same refusal: the cache had not seen the config yet,
// and its create event queues the binding, whose next reconcile checks it.
func (r *VRouterBindingReconciler) createOrUpdateOne(ctx context.Context, binding *vrouterv1.VRouterBinding, d desiredConfig) error {
	log := logf.FromContext(ctx)

	cfg := &vrouterv1.VRouterConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      d.Name,
			Namespace: binding.Namespace,
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, cfg, func() error {
		if cfg.ResourceVersion != "" {
			if err := checkControlled(binding, cfg); err != nil {
				return err
			}
		}
		if cfg.Labels == nil {
			cfg.Labels = map[string]string{}
		}
		cfg.Labels[vrouterv1.LabelBinding] = binding.Name
		cfg.Labels[vrouterv1.LabelTarget] = d.Target.Name
		cfg.Spec = d.Spec
		return controllerutil.SetControllerReference(binding, cfg, r.Scheme)
	})
	if apierrors.IsAlreadyExists(err) {
		return &configNotControlledError{message: alreadyCreatedMessage(d.Name)}
	}
	if err != nil {
		return fmt.Errorf("sync VRouterConfig %q: %w", d.Name, err)
	}
	log.Info("synced VRouterConfig", "name", d.Name)
	return nil
}

// getExistingConfig fetches the generated VRouterConfig named name in the
// binding's namespace, returning (nil, nil) if it does not exist.
func (r *VRouterBindingReconciler) getExistingConfig(ctx context.Context, binding *vrouterv1.VRouterBinding, name string) (*vrouterv1.VRouterConfig, error) {
	var cfg vrouterv1.VRouterConfig
	err := r.Get(ctx, client.ObjectKey{Name: name, Namespace: binding.Namespace}, &cfg)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get VRouterConfig %q: %w", name, err)
	}
	return &cfg, nil
}

// inTargetRefs reports whether targetName still appears in binding's
// targetRefs, by name. Used by gateRemaining to detect a frontier target that
// was evicted from targetRefs mid-rollout.
func inTargetRefs(binding *vrouterv1.VRouterBinding, targetName string) bool {
	for _, ref := range binding.Spec.TargetRefs {
		if ref.Name == targetName {
			return true
		}
	}
	return false
}

// appliedConditionForGeneration returns cfg's Applied condition when it is
// currently True for cfg's own generation — i.e. the most recently rendered
// spec was actually applied, not a stale True left over from before a
// re-render bumped the generation. Returns nil for a missing config (cfg ==
// nil), a config with no Applied condition yet, a False/unknown condition, or
// a True condition whose ObservedGeneration lags cfg.Generation.
func appliedConditionForGeneration(cfg *vrouterv1.VRouterConfig) *metav1.Condition {
	if cfg == nil {
		return nil
	}
	cond := meta.FindStatusCondition(cfg.Status.Conditions, vrouterv1.ConditionApplied)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.ObservedGeneration != cfg.Generation {
		return nil
	}
	return cond
}

// failedForGeneration reports whether cfg is Failed for its current
// generation. Right after the binding rewrites the spec of a Failed config,
// the phase is still the Failed of the previous generation until the config
// controller dispatches the new one; that old result must not halt the
// rollout. The Applied condition carries the generation of the dispatch that
// set the phase.
func failedForGeneration(cfg *vrouterv1.VRouterConfig) bool {
	if cfg.Status.Phase != vrouterv1.PhaseFailed {
		return false
	}
	cond := meta.FindStatusCondition(cfg.Status.Conditions, vrouterv1.ConditionApplied)
	return cond != nil && cond.ObservedGeneration == cfg.Generation
}

// frontierRemaining returns how much longer the walk must wait before
// advancing past the current frontier target: FixedInterval waits
// waitInterval from the frontier stamp; WaitForApplied waits for the
// frontier config to be Applied for its current generation, then for
// waitAfterApplied. A missing frontier config (cfg == nil, e.g. deleted while
// it was the frontier) counts as not yet Applied in WaitForApplied: the walk
// keeps polling rather than erroring. The binding controller writes that
// config again (createOrUpdateOne) when the walk reaches the frontier as a
// first mismatch; for a first mismatch before the frontier, gateRemaining
// keeps only the time gate and does not call this function.
func frontierRemaining(mode string, rollout *vrouterv1.RolloutSpec, cfg *vrouterv1.VRouterConfig, frontier *vrouterv1.RolloutStatus, now time.Time) time.Duration {
	switch mode {
	case vrouterv1.RolloutModeFixedInterval:
		if frontier == nil {
			return 0
		}
		return frontier.LastUpdateTime.Time.Add(rollout.WaitInterval.Duration).Sub(now)
	case vrouterv1.RolloutModeWaitForApplied:
		cond := appliedConditionForGeneration(cfg)
		if cond == nil {
			// Not yet Applied for the current generation (or config missing):
			// time-based poll, no health signal to react to yet.
			return pollInterval(rollout)
		}
		// Applied: soak for waitAfterApplied, measured from the Applied
		// condition's own lastTransitionTime (not the frontier stamp), so a
		// slow apply doesn't shortchange the soak period.
		return cond.LastTransitionTime.Time.Add(rollout.WaitAfterApplied.Duration).Sub(now)
	default:
		return 0
	}
}

// gateRemaining implements the universal write gate: before writing ANY
// first-mismatch target — not only when advancing past the frontier — the
// same wait that would apply to the frontier must first be satisfied. This stops a re-render's first write
// from overlapping with a still in-flight previous-render frontier commit.
func (r *VRouterBindingReconciler) gateRemaining(ctx context.Context, binding *vrouterv1.VRouterBinding, mode string, frontier *vrouterv1.RolloutStatus, next desiredConfig, now time.Time) (time.Duration, error) {
	if frontier == nil || frontier.LastUpdatedTarget == "" {
		// No frontier recorded: first rollout ever, nothing to gate on.
		return 0, nil
	}
	if next.Target.Name == frontier.LastUpdatedTarget {
		// First mismatch IS the frontier itself (render changed while it was
		// still applying): overwrite directly. Single-router commits are
		// already serialized by the config controller's execPID handling.
		return 0, nil
	}
	if !inTargetRefs(binding, frontier.LastUpdatedTarget) {
		// Frontier evicted mid-rollout: degrade to a pure time gate. Never
		// health-gate a target the user just removed — it is often removed
		// precisely because it is dead — but still hold the interval so an
		// overlapping commit is not created.
		d := rolloutWaitDuration(mode, binding.Spec.Rollout)
		return frontier.LastUpdateTime.Time.Add(d).Sub(now), nil
	}

	cfgName := generatedConfigName(binding.Name, frontier.LastUpdatedTarget)
	cfg, err := r.getExistingConfig(ctx, binding, cfgName)
	if err != nil {
		return 0, err
	}
	if cfg == nil || !metav1.IsControlledBy(cfg, binding) {
		// The frontier config is gone or another object controls it: no
		// write of this binding is in flight there, and its Applied
		// condition says nothing about one. Waiting for that condition
		// would wait for ever, because the walk stops at an earlier first
		// mismatch and never writes the frontier again. Keep only the time
		// gate, as for a frontier that left targetRefs.
		d := rolloutWaitDuration(mode, binding.Spec.Rollout)
		return frontier.LastUpdateTime.Time.Add(d).Sub(now), nil
	}
	return frontierRemaining(mode, binding.Spec.Rollout, cfg, frontier, now), nil
}

// rolloutWaitDuration returns the mode-appropriate wait used by the
// frontier-evicted time-degraded gate. FixedInterval uses waitInterval;
// WaitForApplied uses waitAfterApplied (never health-gate a target the user
// just evicted — see gateRemaining).
func rolloutWaitDuration(mode string, rollout *vrouterv1.RolloutSpec) time.Duration {
	if mode == vrouterv1.RolloutModeWaitForApplied {
		return rollout.WaitAfterApplied.Duration
	}
	return rollout.WaitInterval.Duration
}

// postWriteRequeueInterval returns the RequeueAfter used immediately after
// the rollout walk writes a config. FixedInterval requeues at waitInterval —
// the full stagger gap, since it never re-checks health in between.
// WaitForApplied requeues at pollInterval — a short check of whether the
// just-written config has reached Applied yet, since the binding does not
// watch the status of its configs.
func postWriteRequeueInterval(mode string, rollout *vrouterv1.RolloutSpec) time.Duration {
	if mode == vrouterv1.RolloutModeWaitForApplied {
		return pollInterval(rollout)
	}
	return rollout.WaitInterval.Duration
}

// stampRolloutFrontier performs the rollout walk's write-ahead stamp: it
// records the frontier (target, now) in status.rollout and sets the Ready
// condition to False/RolloutInProgress in a single status update, before the
// generated VRouterConfig itself is written. Stamping first means a crash
// between the stamp and the config write leaves the config still mismatched,
// so the next reconcile finds the same first mismatch and retries — there is
// never a state where a config was updated but unrecorded.
//
// The walk decided from the frontier in binding, a cached copy that can
// miss the last stamp while the cache already shows the config written
// after it. The update carries the resourceVersion of that copy, so the API
// server rejects a stamp decided from an old frontier, and the walk returns
// the conflict before it writes any config.
func (r *VRouterBindingReconciler) stampRolloutFrontier(ctx context.Context, binding *vrouterv1.VRouterBinding, targetName string, now time.Time, message string) error {
	binding.Status.Rollout = &vrouterv1.RolloutStatus{
		LastUpdatedTarget: targetName,
		LastUpdateTime:    metav1.NewTime(now),
	}
	meta.SetStatusCondition(&binding.Status.Conditions, metav1.Condition{
		Type:               vrouterv1.ConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             ReasonRolloutInProgress,
		Message:            message,
		ObservedGeneration: binding.Generation,
	})
	return writeStatus(ctx, r.Client, binding, "stamp rollout frontier")
}

// firstHaltingFailedConfig scans desired in targetRefs order and returns the
// first generated VRouterConfig that is Failed for its current generation
// (failedForGeneration) AND whose existing spec
// already matches the desired render for its target -- the halting
// condition for mode: WaitForApplied. The scan covers every desired target, not just the
// frontier, so a completed earlier target that later flips to Failed halts
// the rollout the moment the walk sees it, exactly like a Failed frontier.
//
// A Failed config whose spec differs from the new render is deliberately
// NOT treated as halting: a new render that changes the spec of the failed
// config is how a halted rollout resumes. The normal first-mismatch walk picks it up like
// any other write, gated by gateRemaining exactly as usual -- if it happens
// to be the current frontier, gateRemaining's "first mismatch IS the
// frontier itself" case lets it through immediately.
//
// A config in conflict with an older config of the same target halts the
// walk in the same way: it is never applied, so waiting for it is useless.
// The returned message says why the walk halts.
func (r *VRouterBindingReconciler) firstHaltingFailedConfig(ctx context.Context, binding *vrouterv1.VRouterBinding, desired []desiredConfig) (*vrouterv1.VRouterConfig, string, error) {
	configs, err := listAllConfigs(ctx, r.Client)
	if err != nil {
		return nil, "", err
	}
	for _, d := range desired {
		existing, err := r.getExistingConfig(ctx, binding, d.Name)
		if err != nil {
			return nil, "", err
		}
		if existing == nil {
			continue
		}
		if !metav1.IsControlledBy(existing, binding) {
			// Not a config of this binding: its phase says nothing about
			// the rollout, and the walk stops before it with its own report.
			continue
		}
		if !equality.Semantic.DeepEqual(existing.Spec, d.Spec) {
			// Spec changed for this config: resume path, not a halt.
			continue
		}
		if failedForGeneration(existing) {
			return existing, fmt.Sprintf("VRouterConfig %q is Failed", existing.Name), nil
		}
		if active := activeConfigOtherThan(existing, configs); active != nil {
			return existing, fmt.Sprintf("VRouterConfig %q is not applied: %s", existing.Name,
				targetConflictMessage(existing, active)), nil
		}
	}
	return nil, "", nil
}

// firstTargetConflict returns a message for the first desired config that is
// in conflict with an older VRouterConfig of the same target, or "" when there
// is none. It reads the cache; a config that is not in the cache yet is
// skipped, and its create event queues the binding again.
func (r *VRouterBindingReconciler) firstTargetConflict(ctx context.Context, binding *vrouterv1.VRouterBinding, desired []desiredConfig) (string, error) {
	configs, err := listAllConfigs(ctx, r.Client)
	if err != nil {
		return "", err
	}
	for _, d := range desired {
		for i := range configs {
			own := &configs[i]
			if own.Namespace != binding.Namespace || own.Name != d.Name {
				continue
			}
			if active := activeConfigOtherThan(own, configs); active != nil {
				return fmt.Sprintf("VRouterConfig %q is not applied: %s", own.Name,
					targetConflictMessage(own, active)), nil
			}
		}
	}
	return "", nil
}

// setReadyUnlessConflict sets Ready=True with message, or Ready=False with
// reason TargetConflict when one of the binding's configs is in conflict. The
// conflict report is an update of the binding as read in this reconcile; when
// the binding changed since, the update fails with a conflict.
func (r *VRouterBindingReconciler) setReadyUnlessConflict(ctx context.Context, binding *vrouterv1.VRouterBinding,
	desired []desiredConfig, message string) error {
	conflict, err := r.firstTargetConflict(ctx, binding, desired)
	if err != nil {
		return err
	}
	if conflict == "" {
		return r.setReadyCondition(ctx, binding, metav1.ConditionTrue, "ReconcileSucceeded", message)
	}
	return r.setReadyCondition(ctx, binding, metav1.ConditionFalse, vrouterv1.ReasonTargetConflict, conflict)
}

// reportNotControlled sets Ready=False, reason ConfigNotControlled, with the
// message of err, a configNotControlledError. It returns the write error,
// because the caller schedules no requeue.
func (r *VRouterBindingReconciler) reportNotControlled(ctx context.Context, binding *vrouterv1.VRouterBinding, err error) error {
	return r.setReadyCondition(ctx, binding, metav1.ConditionFalse, vrouterv1.ReasonConfigNotControlled, err.Error())
}

// reportFrontierWait names the reason of the wait in Ready when the walk of
// mode WaitForApplied waits on a frontier config of this binding whose
// target cannot be used. It reads the frontier config from the cache; a
// frontier that left targetRefs gates by time only and needs no report.
func (r *VRouterBindingReconciler) reportFrontierWait(ctx context.Context, binding *vrouterv1.VRouterBinding,
	mode string, frontier *vrouterv1.RolloutStatus) error {
	if mode != vrouterv1.RolloutModeWaitForApplied || frontier == nil ||
		!inTargetRefs(binding, frontier.LastUpdatedTarget) {
		return nil
	}
	cfg, err := r.getExistingConfig(ctx, binding, generatedConfigName(binding.Name, frontier.LastUpdatedTarget))
	if err != nil {
		return err
	}
	r.reportUnusableTarget(ctx, binding, cfg)
	return nil
}

// reportUnusableTarget sets Ready=False, reason RolloutInProgress, with a
// message that names cfg and the reason of its Applied condition, when cfg
// is a config of this binding that is not applied because its target does
// not exist (TargetNotFound) or names a ProxmoxCluster of another namespace
// (UnresolvedReference). The walk keeps waiting on such a config, as on any
// frontier that is not Applied: a create of the target or a fix of the
// reference lets it continue without a change of the binding. Without the
// message, Ready would show only the progress of the last stamp. The write
// error is ignored: the caller always schedules a poll, which decides the
// report again.
func (r *VRouterBindingReconciler) reportUnusableTarget(ctx context.Context, binding *vrouterv1.VRouterBinding,
	cfg *vrouterv1.VRouterConfig) {
	if cfg == nil || !metav1.IsControlledBy(cfg, binding) {
		return
	}
	cond := meta.FindStatusCondition(cfg.Status.Conditions, vrouterv1.ConditionApplied)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.ObservedGeneration != cfg.Generation ||
		(cond.Reason != reasonTargetNotFound && cond.Reason != vrouterv1.ReasonUnresolvedReference) {
		return
	}
	_ = r.setReadyCondition(ctx, binding, metav1.ConditionFalse, ReasonRolloutInProgress,
		fmt.Sprintf("waiting for VRouterConfig %q, which is not applied (%s): %s", cfg.Name, cond.Reason, cond.Message))
}

// firstNotAppliedConfig scans desired in targetRefs order and returns the
// first desiredConfig whose generated VRouterConfig is not Applied for its
// current generation (per appliedConditionForGeneration) -- the walk-
// completion verification for mode: WaitForApplied, where Ready=True means
// that every router of the binding applied the current render. This is a final
// consistency check, not the primary detection path: the any-Failed halt
// above already covers the common failure case; this additionally catches
// e.g. a target that is Pending (never Applied, never Failed) even though
// every desired spec otherwise matches and the frontier itself is Applied.
func (r *VRouterBindingReconciler) firstNotAppliedConfig(ctx context.Context, binding *vrouterv1.VRouterBinding, desired []desiredConfig) (*desiredConfig, error) {
	for i := range desired {
		existing, err := r.getExistingConfig(ctx, binding, desired[i].Name)
		if err != nil {
			return nil, err
		}
		if appliedConditionForGeneration(existing) == nil {
			return &desired[i], nil
		}
	}
	return nil, nil
}

// runRollout implements the serial "update only the first mismatch per
// reconcile" walk shared by mode: FixedInterval and mode: WaitForApplied. It visits
// desired targets in order, writes at most one config (the first whose
// rendered spec differs from the existing generated VRouterConfig, once the
// universal write gate is satisfied), and requeues rather than looping in
// memory. The wait is always computed from persisted state — status.rollout,
// or (WaitForApplied) the frontier config's Applied condition — never from
// in-memory state, so the stagger is a hard guarantee across operator
// restarts and unrelated watch events. The waits of each mode live in
// frontierRemaining/gateRemaining/postWriteRequeueInterval; the walk itself
// branches on the mode only for the checks before it (waitInterval of
// FixedInterval, the halt of WaitForApplied) and for the completion check
// of WaitForApplied.
func (r *VRouterBindingReconciler) runRollout(ctx context.Context, binding *vrouterv1.VRouterBinding, desired []desiredConfig) (ctrl.Result, error) {
	mode := binding.Spec.Rollout.EffectiveMode()
	now := r.now()
	frontier := binding.Status.Rollout

	// FixedInterval has no other gate than waitInterval: without a positive
	// one every reconcile would write the next target. The walk writes
	// nothing; a change of the binding queues it again, so no requeue is
	// scheduled and the Ready write error is returned.
	if wait := binding.Spec.Rollout.WaitInterval.Duration; mode == vrouterv1.RolloutModeFixedInterval && wait <= 0 {
		return ctrl.Result{}, r.setReadyCondition(ctx, binding, metav1.ConditionFalse, ReasonRolloutHalted,
			fmt.Sprintf("spec.rollout.waitInterval is %s; mode FixedInterval needs a waitInterval greater than 0s, "+
				"so no VRouterConfig is written", wait))
	}

	// Any-Failed halt (WaitForApplied only): checked before the walk writes
	// anything, so no further router gets a config while one has failed. FixedInterval
	// ignores Failed by definition -- a failed target does not stop that mode's
	// rollout, so this check is skipped entirely there.
	if mode == vrouterv1.RolloutModeWaitForApplied {
		failed, message, err := r.firstHaltingFailedConfig(ctx, binding, desired)
		if err != nil {
			return ctrl.Result{}, err
		}
		if failed != nil {
			// Halt: no config writes, no frontier stamp, no apply re-dispatch.
			// Requeue at pollInterval purely to observe recovery -- config-level
			// Failed has no auto-retry, so this never re-dispatches the failed
			// apply itself.
			// Write error ignored: the scheduled RequeueAfter below re-attempts
			// this same Ready write on the next poll regardless.
			_ = r.setReadyCondition(ctx, binding, metav1.ConditionFalse, ReasonRolloutHalted, message)
			return ctrl.Result{RequeueAfter: pollInterval(binding.Spec.Rollout)}, nil
		}
	}

	for i, d := range desired {
		existing, err := r.getExistingConfig(ctx, binding, d.Name)
		if err != nil {
			return ctrl.Result{}, err
		}

		// A config that the binding does not control is neither written nor
		// passed, even when its spec matches the render: the walk stops
		// before it, without a stamp, so the frontier never moves past it.
		// The VRouterConfig watch queues the binding again when that config
		// is deleted, so no requeue is scheduled.
		if ncErr := checkControlled(binding, existing); ncErr != nil {
			return ctrl.Result{}, r.reportNotControlled(ctx, binding, ncErr)
		}

		// A config that the binding takes over and whose spec already
		// matches gets only its owner reference and labels written. The
		// spec and so the generation stay the same, so the router gets no
		// apply, and the walk needs no stamp and no wait for this write.
		if existing != nil && !metav1.IsControlledBy(existing, binding) && equality.Semantic.DeepEqual(existing.Spec, d.Spec) {
			if err := r.createOrUpdateOne(ctx, binding, d); err != nil {
				if ncErr := (*configNotControlledError)(nil); errors.As(err, &ncErr) {
					return ctrl.Result{}, r.reportNotControlled(ctx, binding, ncErr)
				}
				return ctrl.Result{}, err
			}
		}

		if existing == nil || !equality.Semantic.DeepEqual(existing.Spec, d.Spec) {
			// First mismatch: the only place that writes a config this reconcile.
			wait, err := r.gateRemaining(ctx, binding, mode, frontier, d, now)
			if err != nil {
				return ctrl.Result{}, err
			}
			if wait > 0 {
				if err := r.reportFrontierWait(ctx, binding, mode, frontier); err != nil {
					return ctrl.Result{}, err
				}
				return ctrl.Result{RequeueAfter: wait}, nil
			}

			message := fmt.Sprintf("%d/%d targets updated", i+1, len(desired))
			if err := r.stampRolloutFrontier(ctx, binding, d.Target.Name, now, message); err != nil {
				return ctrl.Result{}, err
			}
			if err := r.createOrUpdateOne(ctx, binding, d); err != nil {
				// Another object created or took over the config after the
				// read above. The stamp stays first so that a crash between
				// stamp and write never shortens the wait; for a refused
				// write the previous frontier is put back in the same status
				// update as the Ready report. A stamp left on a target that
				// was never written would let the walk write it at once, as
				// "first mismatch is the frontier", without the wait of the
				// previous frontier.
				if ncErr := (*configNotControlledError)(nil); errors.As(err, &ncErr) {
					binding.Status.Rollout = frontier
					return ctrl.Result{}, r.reportNotControlled(ctx, binding, ncErr)
				}
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: postWriteRequeueInterval(mode, binding.Spec.Rollout)}, nil
		}

		// Spec matches. If this target isn't the frontier, it either never
		// needed an update or completed earlier — advance.
		if frontier == nil || d.Target.Name != frontier.LastUpdatedTarget {
			continue
		}

		// Spec matches AND this is the frontier: wait out its interval
		// before advancing past it.
		if remaining := frontierRemaining(mode, binding.Spec.Rollout, existing, frontier, now); remaining > 0 {
			if mode == vrouterv1.RolloutModeWaitForApplied {
				r.reportUnusableTarget(ctx, binding, existing)
			}
			return ctrl.Result{RequeueAfter: remaining}, nil
		}
	}

	// Walk completed with no mismatch and the frontier's wait elapsed: the
	// staggered writes are finished. status.rollout is left in place — a
	// stale frontier is harmless since its wait has already elapsed.
	if mode == vrouterv1.RolloutModeWaitForApplied {
		// Final consistency verification, not the primary detection path (the
		// any-Failed halt above is): Ready only becomes the fleet-level
		// "rollout completed" True once every generated config -- not just
		// the frontier the walk just finished waiting on -- is Applied for
		// its current generation, so that kubectl wait on Ready waits for the
		// whole fleet.
		notApplied, err := r.firstNotAppliedConfig(ctx, binding, desired)
		if err != nil {
			return ctrl.Result{}, err
		}
		if notApplied != nil {
			// Write error ignored: the scheduled RequeueAfter below re-attempts
			// this same Ready write on the next poll regardless.
			_ = r.setReadyCondition(ctx, binding, metav1.ConditionFalse, ReasonRolloutInProgress, "waiting for all configs Applied")
			return ctrl.Result{RequeueAfter: pollInterval(binding.Spec.Rollout)}, nil
		}
		// Terminal path with no other scheduled requeue: propagate a failed
		// write so controller-runtime retries with backoff, instead of
		// reporting a completed rollout that never actually reached Ready=True.
		message := fmt.Sprintf("All %d VRouterConfigs applied.", len(desired))
		if err := r.setReadyCondition(ctx, binding, metav1.ConditionTrue, "ReconcileSucceeded", message); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// Terminal path with no other scheduled requeue: same rationale as above.
	return ctrl.Result{}, r.setReadyUnlessConflict(ctx, binding, desired, "All VRouterConfigs reconciled successfully.")
}

func (r *VRouterBindingReconciler) onChange(ctx context.Context, _ ctrl.Request, binding *vrouterv1.VRouterBinding) (ctrl.Result, error) {
	// Render the desired VRouterConfig for every target first, then clean up
	// orphans, before any writes, so a render error writes nothing. Every
	// reconcile re-renders and walks from the top regardless of mode, which
	// is what lets a mid-rollout spec change "restart" the walk implicitly
	// (the universal write gate then preserves the stagger across renders).
	desired, err := r.renderAll(ctx, binding)
	var refErr *referenceError
	if errors.As(err, &refErr) {
		// Nothing is written and no orphan is deleted. A change of the
		// binding, or the create event of a missing object, queues it
		// again; the Ready write error is returned because no requeue is
		// scheduled.
		return ctrl.Result{}, r.setReadyCondition(ctx, binding, metav1.ConditionFalse,
			vrouterv1.ReasonUnresolvedReference, refErr.message)
	}
	if err != nil {
		// The render error, not a status write failure, is the real cause:
		// return it unmasked even if the Ready-condition write also fails.
		_ = r.setReadyCondition(ctx, binding, metav1.ConditionFalse, "ReconcileError", err.Error())
		return ctrl.Result{}, err
	}

	if err := r.cleanupOrphans(ctx, binding, desired); err != nil {
		_ = r.setReadyCondition(ctx, binding, metav1.ConditionFalse, "ReconcileError", err.Error())
		return ctrl.Result{}, err
	}

	// Mode dispatch: RolloutModeFixedInterval and RolloutModeWaitForApplied
	// both take the shared serial rollout walk (runRollout); only
	// RolloutModeDisabled keeps the one-pass write-everything behavior.
	switch binding.Spec.Rollout.EffectiveMode() {
	case vrouterv1.RolloutModeFixedInterval, vrouterv1.RolloutModeWaitForApplied:
		return r.runRollout(ctx, binding, desired)
	}

	notControlled, err := r.createOrUpdateAll(ctx, binding, desired)
	if err != nil {
		_ = r.setReadyCondition(ctx, binding, metav1.ConditionFalse, "ReconcileError", err.Error())
		return ctrl.Result{}, err
	}
	if notControlled != "" {
		// Like a target conflict: the other configs are written, no requeue
		// is scheduled, and the Ready write error is returned. The
		// VRouterConfig watch queues the binding again when the config in
		// the way is deleted.
		return ctrl.Result{}, r.setReadyCondition(ctx, binding, metav1.ConditionFalse,
			vrouterv1.ReasonConfigNotControlled, notControlled)
	}

	// Terminal path with no other scheduled requeue (mode: Disabled writes
	// everything in one pass, same as the rollout walk's completion above):
	// propagate a failed write instead of reporting success with the write
	// lost.
	return ctrl.Result{}, r.setReadyUnlessConflict(ctx, binding, desired, "All VRouterConfigs reconciled successfully.")
}

// SetupWithManager sets up the controller with the Manager.
func (r *VRouterBindingReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&vrouterv1.VRouterBinding{}).
		// Re-reconcile bindings when the template they reference changes.
		Watches(&vrouterv1.VRouterTemplate{}, handler.EnqueueRequestsFromMapFunc(r.bindingsForTemplate)).
		// Re-reconcile bindings when a target they reference changes.
		Watches(&vrouterv1.VRouterTarget{}, handler.EnqueueRequestsFromMapFunc(r.bindingsForTarget)).
		// Re-reconcile bindings when a VRouterParams they reference changes.
		Watches(&vrouterv1.VRouterParams{}, handler.EnqueueRequestsFromMapFunc(r.bindingsForParams)).
		// Re-reconcile the bindings whose configs share a target with a
		// config that was created, deleted or retargeted, so that their
		// Ready condition reports a target conflict, or its end; and the
		// bindings that generate a config of that name, so that a binding
		// blocked by a config that it does not control writes its own
		// config once that one is deleted.
		Watches(&vrouterv1.VRouterConfig{}, handler.EnqueueRequestsFromMapFunc(r.bindingsForConfig),
			builder.WithPredicates(targetUseChanged)).
		Named("vrouterbinding").
		Complete(r)
}

// bindingsForTemplate returns reconcile requests for all VRouterBindings that
// reference the given VRouterTemplate (via templateRef or templateRefs).
func (r *VRouterBindingReconciler) bindingsForTemplate(ctx context.Context, obj client.Object) []reconcile.Request {
	var list vrouterv1.VRouterBindingList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		for _, ref := range effectiveTemplateRefs(&list.Items[i]) {
			ns := vrouterv1.ResolveNamespace(ref, list.Items[i].Namespace)
			if ref.Name == obj.GetName() && ns == obj.GetNamespace() {
				reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
				break
			}
		}
	}
	return reqs
}

// bindingsForTarget returns reconcile requests for all VRouterBindings that
// reference the given VRouterTarget.
func (r *VRouterBindingReconciler) bindingsForTarget(ctx context.Context, obj client.Object) []reconcile.Request {
	var list vrouterv1.VRouterBindingList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		for _, ref := range list.Items[i].Spec.TargetRefs {
			ns := vrouterv1.ResolveNamespace(ref, list.Items[i].Namespace)
			if ref.Name == obj.GetName() && ns == obj.GetNamespace() {
				reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
				break
			}
		}
	}
	return reqs
}

// bindingsForConfig returns the requests of bindingsOnSameTarget and of
// bindingsNamingConfig, each binding once.
func (r *VRouterBindingReconciler) bindingsForConfig(ctx context.Context, obj client.Object) []reconcile.Request {
	reqs := r.bindingsOnSameTarget(ctx, obj)
	for _, req := range r.bindingsNamingConfig(ctx, obj) {
		if !slices.Contains(reqs, req) {
			reqs = append(reqs, req)
		}
	}
	return reqs
}

// bindingsNamingConfig returns reconcile requests for the bindings of obj's
// namespace that generate a VRouterConfig with obj's name, whoever controls
// obj. A config without a controller owner reference, or controlled by
// another object, maps to no binding through its owner, yet it blocks the
// binding whose generated name it has.
func (r *VRouterBindingReconciler) bindingsNamingConfig(ctx context.Context, obj client.Object) []reconcile.Request {
	var list vrouterv1.VRouterBindingList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		for _, ref := range list.Items[i].Spec.TargetRefs {
			if generatedConfigName(list.Items[i].Name, ref.Name) == obj.GetName() {
				reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
				break
			}
		}
	}
	return reqs
}

// bindingsOnSameTarget returns reconcile requests for the bindings that own
// obj or another VRouterConfig of the same target.
func (r *VRouterBindingReconciler) bindingsOnSameTarget(ctx context.Context, obj client.Object) []reconcile.Request {
	cfg, ok := obj.(*vrouterv1.VRouterConfig)
	if !ok {
		return nil
	}
	configs := append(configsSharingTarget(ctx, r.Client, obj), *cfg)
	seen := map[client.ObjectKey]bool{}
	var reqs []reconcile.Request
	for i := range configs {
		owner := metav1.GetControllerOf(&configs[i])
		if owner == nil || owner.Kind != "VRouterBinding" {
			continue
		}
		key := client.ObjectKey{Namespace: configs[i].Namespace, Name: owner.Name}
		if !seen[key] {
			seen[key] = true
			reqs = append(reqs, reconcile.Request{NamespacedName: key})
		}
	}
	return reqs
}

// bindingsForParams returns reconcile requests for all VRouterBindings that
// reference the given VRouterParams (via paramsRefs).
func (r *VRouterBindingReconciler) bindingsForParams(ctx context.Context, obj client.Object) []reconcile.Request {
	var list vrouterv1.VRouterBindingList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		for _, ref := range list.Items[i].Spec.ParamsRefs {
			ns := vrouterv1.ResolveNamespace(ref, list.Items[i].Namespace)
			if ref.Name == obj.GetName() && ns == obj.GetNamespace() {
				reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
				break
			}
		}
	}
	return reqs
}
