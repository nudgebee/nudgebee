import { createContext, useCallback, useContext, useMemo, useRef, useState } from 'react';
import apiAccount from '@api1/account';

const DataContext = createContext();

let globalClusterData = [];

export const DataProvider = ({ children }) => {
  const [podLog, setPodLog] = useState({
    accountId: '',
    query: {},
  });
  const [selectedCluster, setSelectedCluster] = useState({});
  const [autoOptimizeName, setAutoOptimizeName] = useState('');
  const [allCluster, setAllCluster] = useState(null);
  const [providerCapabilities, setProviderCapabilities] = useState([]);
  // The account this context's providerCapabilities belongs to, so a consumer that needs
  // them can ask without every mounted page re-fetching for an account nothing on it reads.
  // null on failure, so a transient error can be retried by a later ensure() call.
  const fetchedCapabilitiesAccountRef = useRef(null);
  // Guards against an older account's fetch resolving after a newer one started (e.g. A -> B
  // -> A fast enough for A's first response to land last) from overwriting fresher data.
  const capabilitiesRequestRef = useRef(0);

  // Stable references so the useMemo below only recomputes when state changes,
  // not on every parent re-render (e.g. route navigation). 47 components consume this context.
  const setAutoOptimizeNameRequest = useCallback((name) => {
    setAutoOptimizeName(name);
  }, []);

  const setPodLogRequest = useCallback((accountId, query) => {
    setPodLog((prevPodLog) => {
      if (prevPodLog.accountId === accountId && prevPodLog.query === query) {
        return prevPodLog;
      }
      return { ...prevPodLog, accountId, query };
    });
  }, []);

  const setAllClusterGlobal = useCallback((clusters) => {
    globalClusterData = clusters;
    setAllCluster(clusters);
  }, []);

  // Fetches provider capabilities for accountId, skipping if already fetched for it. Called
  // by the handful of components that actually read providerCapabilities (traces/service-map/
  // log-pattern tabs), not globally on cluster selection — most pages never need this.
  const ensureProviderCapabilities = useCallback((accountId) => {
    if (!accountId || fetchedCapabilitiesAccountRef.current === accountId) return;
    fetchedCapabilitiesAccountRef.current = accountId;
    const requestId = ++capabilitiesRequestRef.current;
    setProviderCapabilities([]);
    apiAccount
      .listProviderCapabilities({ account_id: accountId })
      .then((res) => {
        if (requestId !== capabilitiesRequestRef.current) return;
        const entries = res?.data?.data?.observability_list_provider_capabilities ?? [];
        setProviderCapabilities(entries);
      })
      .catch(() => {
        if (requestId !== capabilitiesRequestRef.current) return;
        fetchedCapabilitiesAccountRef.current = null;
        setProviderCapabilities([]);
      });
  }, []);

  const value = useMemo(
    () => ({
      autoOptimizeName,
      setAutoOptimizeNameRequest,
      podLog,
      setPodLogRequest,
      selectedCluster,
      setSelectedCluster,
      setAllCluster: setAllClusterGlobal,
      allCluster,
      providerCapabilities,
      ensureProviderCapabilities,
    }),
    [
      autoOptimizeName,
      setAutoOptimizeNameRequest,
      podLog,
      setPodLogRequest,
      selectedCluster,
      setSelectedCluster,
      setAllClusterGlobal,
      allCluster,
      providerCapabilities,
      ensureProviderCapabilities,
    ]
  );

  return <DataContext.Provider value={value}>{children}</DataContext.Provider>;
};

export const useData = () => {
  return useContext(DataContext);
};

export function getClusterData(id) {
  if (globalClusterData && globalClusterData.length > 0) {
    return globalClusterData.find((item) => item.value === id);
  }
  return null;
}
