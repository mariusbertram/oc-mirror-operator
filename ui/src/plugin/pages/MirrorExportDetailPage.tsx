import React from 'react';
import { consoleFetch } from '@openshift-console/dynamic-plugin-sdk';
import { setFetchImpl, setApiBaseUrl } from '../../api/client';
import { MirrorExportDetail } from '../../pages/MirrorExports/MirrorExportDetail';

setFetchImpl((url, init) => consoleFetch(url, init));
setApiBaseUrl('/api/proxy/plugin/oc-mirror-operator/resourceapi');

const MirrorExportDetailPage: React.FC<Record<string, unknown>> = (props) => <MirrorExportDetail {...props} />;

export default MirrorExportDetailPage;
