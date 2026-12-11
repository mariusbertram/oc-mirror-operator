import React from 'react';
import { consoleFetch } from '@openshift-console/dynamic-plugin-sdk';
import { setFetchImpl, setApiBaseUrl } from '../../api/client';
import { MirrorExportList } from '../../pages/MirrorExports/MirrorExportList';

setFetchImpl((url, init) => consoleFetch(url, init));
setApiBaseUrl('/api/proxy/plugin/oc-mirror-operator/resourceapi');

const MirrorExportListPage: React.FC<Record<string, unknown>> = (props) => <MirrorExportList {...props} />;

export default MirrorExportListPage;
