import React, { useEffect, useMemo, useState } from 'react';
import {
  Alert,
  Button,
  Form,
  FormGroup,
  FormHelperText,
  FormSelect,
  FormSelectOption,
  HelperText,
  HelperTextItem,
  Spinner,
} from '@patternfly/react-core';
import { ConfirmationModal } from '@compat';
import { attachImageSet } from '../api/client';
import type { ImageSetInventoryRow, TargetDetail } from '../api/types';

interface AttachImageSetModalProps {
  isOpen: boolean;
  target: TargetDetail;
  inventory: ImageSetInventoryRow[];
  inventoryLoading: boolean;
  inventoryError: string | null;
  onClose: () => void;
  onAttached: (imageSetName: string, sharedWith: string[]) => void;
}

export const AttachImageSetModal: React.FC<AttachImageSetModalProps> = ({
  isOpen,
  target,
  inventory,
  inventoryLoading,
  inventoryError,
  onClose,
  onAttached,
}) => {
  const [selected, setSelected] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const [submitError, setSubmitError] = useState<string | null>(null);

  const attachedSet = useMemo(
    () => new Set(target.imageSets.map((is) => is.name)),
    [target.imageSets],
  );

  // Build candidate list from same-namespace ImageSets not already attached to this target.
  const candidates = useMemo(() => {
    const byName = new Map<string, Set<string>>();
    for (const row of inventory) {
      if (row.namespace !== target.namespace) continue;
      if (attachedSet.has(row.name)) continue;
      if (!byName.has(row.name)) {
        byName.set(row.name, new Set<string>());
      }
      if (row.targetName && row.targetName !== target.name) {
        byName.get(row.name)?.add(row.targetName);
      }
    }
    return Array.from(byName.entries())
      .map(([name, otherTargets]) => ({
        name,
        otherTargets: Array.from(otherTargets).sort(),
      }))
      .sort((a, b) => a.name.localeCompare(b.name));
  }, [inventory, target.namespace, target.name, attachedSet]);

  useEffect(() => {
    if (!isOpen) return;
    setSubmitError(null);
    setSelected((prev) => {
      if (prev && candidates.some((c) => c.name === prev)) return prev;
      return candidates[0]?.name ?? '';
    });
  }, [isOpen, candidates]);

  const selectedCandidate = useMemo(
    () => candidates.find((c) => c.name === selected) ?? null,
    [candidates, selected],
  );

  const handleClose = () => {
    if (submitting) return;
    setSubmitError(null);
    onClose();
  };

  const handleAttach = async () => {
    if (!selectedCandidate || submitting) return;
    setSubmitting(true);
    setSubmitError(null);
    try {
      await attachImageSet(
        target.namespace,
        target.name,
        selectedCandidate.name,
        target.resourceVersion,
      );
      onAttached(selectedCandidate.name, selectedCandidate.otherTargets);
    } catch (e: unknown) {
      setSubmitError(e instanceof Error ? e.message : String(e));
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <ConfirmationModal
      isOpen={isOpen}
      onClose={handleClose}
      title="Attach existing ImageSet"
      variant="medium"
      footer={
        <div className="mirror-modal-actions">
          <Button
            variant="primary"
            onClick={handleAttach}
            isLoading={submitting}
            isDisabled={submitting || !selectedCandidate || inventoryLoading}
          >
            Attach ImageSet
          </Button>
          <Button variant="link" onClick={handleClose} isDisabled={submitting}>
            Cancel
          </Button>
        </div>
      }
    >
      <Form>
        <p>
          Attach an existing ImageSet from namespace <strong>{target.namespace}</strong> to{' '}
          <strong>{target.name}</strong>. Existing bindings on this target will be preserved.
        </p>

        {inventoryLoading && <Spinner size="md" />}
        {inventoryError && (
          <Alert variant="danger" title="Could not load ImageSets in this namespace" isInline>
            {inventoryError}
          </Alert>
        )}

        {!inventoryLoading && !inventoryError && candidates.length === 0 && (
          <Alert variant="info" title="No unattached ImageSets available" isInline>
            Every ImageSet in namespace <strong>{target.namespace}</strong> is already attached to this target, or none exist yet.
          </Alert>
        )}

        {!inventoryLoading && candidates.length > 0 && (
          <FormGroup label="ImageSet" isRequired fieldId="attach-imageset-select">
            <FormSelect
              id="attach-imageset-select"
              aria-label="Select ImageSet to attach"
              value={selected}
              onChange={(_e, v) => setSelected(v)}
              isDisabled={submitting}
            >
              {candidates.map((c) => (
                <FormSelectOption
                  key={c.name}
                  value={c.name}
                  label={
                    c.otherTargets.length > 0
                      ? `${c.name} (shared with: ${c.otherTargets.join(', ')})`
                      : `${c.name} (unbound)`
                  }
                />
              ))}
            </FormSelect>
            <FormHelperText>
              <HelperText>
                <HelperTextItem>
                  Only ImageSets in namespace {target.namespace} can be attached to this target.
                </HelperTextItem>
              </HelperText>
            </FormHelperText>
          </FormGroup>
        )}

        {selectedCandidate && selectedCandidate.otherTargets.length > 0 && (
          <Alert variant="info" title="Shared ImageSet" isInline>
            <strong>{selectedCandidate.name}</strong> is already attached to{' '}
            <strong>{selectedCandidate.otherTargets.join(', ')}</strong>. Attaching it to{' '}
            <strong>{target.name}</strong> will mirror its content into this target independently without affecting other targets.
          </Alert>
        )}

        {submitError && (
          <Alert variant="danger" title="Could not attach ImageSet" isInline>
            {submitError}
          </Alert>
        )}
      </Form>
    </ConfirmationModal>
  );
};
