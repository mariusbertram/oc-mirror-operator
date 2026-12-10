import React, { useCallback, useEffect, useState } from 'react';
import {
  Alert,
  Button,
  Card,
  CardBody,
  CardTitle,
  DescriptionList,
  DescriptionListDescription,
  DescriptionListGroup,
  DescriptionListTerm,
  Flex,
  FlexItem,
  Form,
  FormGroup,
  FormHelperText,
  FormSelect,
  FormSelectOption,
  HelperText,
  HelperTextItem,
  Label,
  Spinner,
  Title,
} from '@patternfly/react-core';
import { Table, Tbody, Td, Th, Thead, Tr } from '@patternfly/react-table';
import { ConfirmationModal } from '@compat';
import { getApiUrl, getMirrorTargetCleanup, patchMirrorTargetCleanup } from '../../api/client';
import type { CleanupPolicy, TargetCleanupResponse } from '../../api/types';

interface TargetCleanupSectionProps {
  namespace: string;
  targetName: string;
  onPolicyChanged?: () => void;
}

export const TargetCleanupSection: React.FC<TargetCleanupSectionProps> = ({
  namespace,
  targetName,
  onPolicyChanged,
}) => {
  const [data, setData] = useState<TargetCleanupResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [selectedPolicy, setSelectedPolicy] = useState<CleanupPolicy>('Retain');
  const [confirmDeleteOpen, setConfirmDeleteOpen] = useState(false);
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState<string | null>(null);
  const [saveSuccess, setSaveSuccess] = useState<string | null>(null);

  const load = useCallback(() => {
    setLoading(true);
    setError(null);
    getMirrorTargetCleanup(namespace, targetName)
      .then((res) => {
        setData(res);
        setSelectedPolicy(res.policy);
      })
      .catch((e: Error) => setError(e.message))
      .finally(() => setLoading(false));
  }, [namespace, targetName]);

  useEffect(() => {
    load();
  }, [load]);

  const applyPolicy = async (policy: CleanupPolicy) => {
    setSaving(true);
    setSaveError(null);
    setSaveSuccess(null);
    try {
      await patchMirrorTargetCleanup(namespace, targetName, policy);
      setConfirmDeleteOpen(false);
      setSaveSuccess(
        policy === 'Delete'
          ? 'Cleanup policy updated to Delete. Future detachments or spec narrowing will schedule cleanup Jobs, and architecture pruning is now active for the next reconcile.'
          : 'Cleanup policy updated to Retain. Future detachments or spec narrowing will leave images in the registry.',
      );
      load();
      onPolicyChanged?.();
    } catch (e: unknown) {
      setSaveError(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  const handleSaveClick = () => {
    if (!data) return;
    if (selectedPolicy === 'Delete' && data.policy !== 'Delete') {
      setConfirmDeleteOpen(true);
      return;
    }
    void applyPolicy(selectedPolicy);
  };

  const jobStateColor = (state: string): 'green' | 'blue' | 'red' | 'grey' => {
    switch (state) {
      case 'succeeded':
        return 'green';
      case 'running':
        return 'blue';
      case 'failed':
        return 'red';
      default:
        return 'grey';
    }
  };

  if (loading && !data) {
    return (
      <Card>
        <CardTitle>Cleanup Policy &amp; Ongoing Cleanup</CardTitle>
        <CardBody>
          <Spinner size="md" />
        </CardBody>
      </Card>
    );
  }

  return (
    <Card>
      <CardTitle>Cleanup Policy &amp; Ongoing Cleanup</CardTitle>
      <CardBody>
        {error && (
          <Alert variant="danger" title="Failed to load cleanup status" isInline style={{ marginBottom: 16 }}>
            {error}
          </Alert>
        )}
        {saveError && (
          <Alert variant="danger" title="Failed to update cleanup policy" isInline style={{ marginBottom: 16 }}>
            {saveError}
          </Alert>
        )}
        {saveSuccess && (
          <Alert variant="success" title={saveSuccess} isInline style={{ marginBottom: 16 }} />
        )}

        {data && (
          <Flex direction={{ default: 'column' }} gap={{ default: 'gapMd' }}>
            <FlexItem>
              <Form onSubmit={(e) => e.preventDefault()}>
                <FormGroup
                  label="Registry cleanup policy (mirror.openshift.io/cleanup-policy)"
                  fieldId="target-cleanup-policy"
                >
                  <Flex gap={{ default: 'gapSm' }} alignItems={{ default: 'alignItemsCenter' }} style={{ marginBottom: 8 }}>
                    <FlexItem>
                      <span>Persisted policy: </span>
                      <Label isCompact color={data.policy === 'Delete' ? 'orange' : 'blue'}>
                        {data.policy}
                      </Label>
                    </FlexItem>
                  </Flex>
                  <FormSelect
                    id="target-cleanup-policy"
                    aria-label="Registry cleanup policy"
                    value={selectedPolicy}
                    onChange={(_e, v) => setSelectedPolicy(v as CleanupPolicy)}
                  >
                    <FormSelectOption value="Retain" label="Retain (default) — keep mirrored images in the target registry" />
                    <FormSelectOption
                      value="Delete"
                      label="Delete — remove orphaned images from the target registry on detach or spec narrowing"
                    />
                  </FormSelect>
                  <FormHelperText>
                    <HelperText>
                      <HelperTextItem>
                        Controls whether ImageSet detachments or spec narrowing schedule registry cleanup Jobs. Switching to Delete also enables architecture pruning on the next reconcile: if any ImageSet&apos;s architecture selection was narrowed while set to Retain, surplus architectures of already-mirrored images will be deleted.
                      </HelperTextItem>
                    </HelperText>
                  </FormHelperText>
                </FormGroup>

                <Flex gap={{ default: 'gapSm' }}>
                  <FlexItem>
                    <Button
                      variant="primary"
                      onClick={handleSaveClick}
                      isDisabled={saving || selectedPolicy === data.policy}
                      isLoading={saving}
                    >
                      Save cleanup policy
                    </Button>
                  </FlexItem>
                  <FlexItem>
                    <Button
                      variant="secondary"
                      onClick={() => {
                        setSelectedPolicy(data.policy);
                        setSaveError(null);
                        setSaveSuccess(null);
                      }}
                      isDisabled={saving || selectedPolicy === data.policy}
                    >
                      Reset
                    </Button>
                  </FlexItem>
                  <FlexItem>
                    <Button variant="link" onClick={load} isDisabled={loading}>
                      Refresh cleanup status
                    </Button>
                  </FlexItem>
                </Flex>
              </Form>
            </FlexItem>

            <FlexItem>
              <Title headingLevel="h3" size="md" style={{ marginBottom: 8 }}>
                Ongoing cleanup &amp; status (read-only)
              </Title>
              <DescriptionList isCompact>
                <DescriptionListGroup>
                  <DescriptionListTerm>Cleanup condition</DescriptionListTerm>
                  <DescriptionListDescription>
                    {data.cleanupCondition ? (
                      <Flex gap={{ default: 'gapSm' }} alignItems={{ default: 'alignItemsCenter' }}>
                        <FlexItem>
                          <Label isCompact color={data.cleanupCondition.status === 'True' ? 'green' : 'orange'}>
                            {data.cleanupCondition.status}
                          </Label>
                        </FlexItem>
                        <FlexItem>
                          <code className="mirror-mono">{data.cleanupCondition.reason}</code>
                        </FlexItem>
                        <FlexItem>{data.cleanupCondition.message}</FlexItem>
                      </Flex>
                    ) : (
                      <span>No Cleanup condition reported.</span>
                    )}
                  </DescriptionListDescription>
                </DescriptionListGroup>

                <DescriptionListGroup>
                  <DescriptionListTerm>Pending cleanup entries (status.pendingCleanup)</DescriptionListTerm>
                  <DescriptionListDescription>
                    {data.pendingCleanup.length > 0 ? (
                      <Flex gap={{ default: 'gapSm' }}>
                        {data.pendingCleanup.map((entry) => (
                          <FlexItem key={entry}>
                            <Label isCompact color="orange">{entry}</Label>
                          </FlexItem>
                        ))}
                      </Flex>
                    ) : (
                      <span>None</span>
                    )}
                  </DescriptionListDescription>
                </DescriptionListGroup>

                <DescriptionListGroup>
                  <DescriptionListTerm>Tracked ImageSets (status.knownImageSets — internal bookkeeping)</DescriptionListTerm>
                  <DescriptionListDescription>
                    {data.knownImageSets.length > 0 ? (
                      <code className="mirror-mono">{data.knownImageSets.join(', ')}</code>
                    ) : (
                      <span>(none)</span>
                    )}
                  </DescriptionListDescription>
                </DescriptionListGroup>
              </DescriptionList>
            </FlexItem>

            <FlexItem>
              <Title headingLevel="h3" size="md" style={{ marginBottom: 8 }}>
                Cleanup Jobs
              </Title>
              {!data.jobsAuthorized ? (
                <Alert variant="info" title="Cleanup Job list unavailable" isInline>
                  Your user does not have permission to list <code className="mirror-mono">batch/v1</code> Jobs in namespace <code className="mirror-mono">{namespace}</code>.
                </Alert>
              ) : data.jobs.length === 0 ? (
                <p>No active or recent cleanup Jobs for this MirrorTarget.</p>
              ) : (
                <Table aria-label="Cleanup Jobs" variant="compact">
                  <Thead>
                    <Tr>
                      <Th>Job</Th>
                      <Th>Target entry</Th>
                      <Th>State</Th>
                      <Th>Active / Succeeded / Failed</Th>
                    </Tr>
                  </Thead>
                  <Tbody>
                    {data.jobs.map((job) => (
                      <Tr key={job.name}>
                        <Td dataLabel="Job">
                          {getApiUrl('') ? (
                            <a href={job.consoleUrl}>
                              <code className="mirror-mono">{job.name}</code>
                            </a>
                          ) : (
                            <code className="mirror-mono">{job.name}</code>
                          )}
                        </Td>
                        <Td dataLabel="Target entry">{job.entry || '—'}</Td>
                        <Td dataLabel="State">
                          <Label isCompact color={jobStateColor(job.state)}>
                            {job.state}
                          </Label>
                        </Td>
                        <Td dataLabel="Active / Succeeded / Failed">
                          {job.active} / {job.succeeded} / {job.failed}
                        </Td>
                      </Tr>
                    ))}
                  </Tbody>
                </Table>
              )}
            </FlexItem>
          </Flex>
        )}

        <ConfirmationModal
          isOpen={confirmDeleteOpen}
          onClose={() => {
            if (!saving) setConfirmDeleteOpen(false);
          }}
          title="Enable registry deletion on cleanup?"
          footer={
            <div className="mirror-modal-actions">
              <Button
                variant="danger"
                onClick={() => void applyPolicy('Delete')}
                isLoading={saving}
                isDisabled={saving}
              >
                Enable Delete policy
              </Button>
              <Button
                variant="link"
                onClick={() => setConfirmDeleteOpen(false)}
                isDisabled={saving}
              >
                Cancel
              </Button>
            </div>
          }
        >
          <p>
            Setting <code className="mirror-mono">mirror.openshift.io/cleanup-policy=Delete</code> on{' '}
            <strong>{targetName}</strong> allows the operator to delete images from the target registry when an ImageSet is detached or its spec is narrowed. Shared images still referenced by other ImageSets on this target are preserved.
          </p>
          <Alert
            variant="warning"
            title="Architecture pruning can delete surplus architectures on the next reconcile"
            isInline
            style={{ marginTop: 12 }}
          >
            Switching to <strong>Delete</strong> does not launch a cleanup Job for previously detached ImageSets, but it enables architecture pruning on the next reconcile. If an ImageSet&apos;s architecture selection was narrowed while the policy was <code className="mirror-mono">Retain</code>, surplus architectures of already-mirrored images will be deleted from the target registry.
          </Alert>
          {saveError && (
            <Alert variant="danger" title="Could not update cleanup policy" isInline>
              {saveError}
            </Alert>
          )}
        </ConfirmationModal>
      </CardBody>
    </Card>
  );
};
