import { useCallback, useEffect, useRef, useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import { api, ApiError } from "../api/client";
import type { DiagnosticsCapabilities } from "../api/client";
import type { Credential, Device, FirmwareImage, Job, ParameterCache, ParameterHistoryEntry, UploadedFile } from "../api/types";
import { StatusBadge } from "../components/StatusBadge";
import { DeviceConsole } from "../components/DeviceConsole";
import { DeviceCompatibility } from "../components/DeviceCompatibility";
import { DeviceOnboardingPanel } from "../components/DeviceOnboardingPanel";
import { RemoteShell } from "../components/RemoteShell";
import { DeviceWebGUI } from "../components/DeviceWebGUI";
import { VPNTunnel } from "../components/VPNTunnel";
import { DeviceTenancy } from "../components/DeviceTenancy";
import { DeviceSale } from "../components/DeviceSale";
import { fmtBytes, timeAgo } from "../lib/format";
import { useAuth } from "../auth/useAuth";
import { canManage, canWrite } from "../auth/roles";
import { useLive } from "../lib/useLive";
import { ConnectivityTimeline } from "../components/ConnectivityTimeline";
import { ParameterBrowser } from "../components/ParameterBrowser";
import { toast } from "../lib/toast";
import { MeshTopology } from "../components/MeshTopology";
import { WiFiNetworksPanel } from "../components/WiFiNetworksPanel";
import { SignalPanel } from "../components/SignalPanel";
import { SimPanel } from "../components/SimPanel";
import { WiFiInsights } from "../components/WiFiInsights";
import { XmppPanel } from "../components/XmppPanel";
import { VipBadge } from "../components/SubscriberLookup";
import { SubscriberProfileEditor } from "../components/SubscriberProfileEditor";
import { DeviceSubscriberPanel } from "../components/DeviceSubscriberPanel";
import { useMeshTopology } from "../lib/useMeshTopology";
import { deviceLink, gatewayName, isMeshSatellite, satelliteReachabilityNote, satelliteRebootWarning } from "../lib/mesh";
import { skippedNote, unsupportedReason } from "../lib/diagnostics";
import { SubNav } from "../components/SubNav";
import { deviceCapabilities, devicePath, visibleSections, type DeviceSectionId } from "../lib/deviceSections";
import { confirmDialog } from "../lib/confirm";
import { HEALTH_PATHS, deviceHealth } from "../lib/deviceHealth";
import { DeviceHealthRow } from "../components/DeviceHealthRow";
import { ReadParametersPanel } from "../components/ReadParametersPanel";
import { plainLabel } from "../lib/labels";

// What each sub-page reads on open and on every poll, so a page loads only
// what it shows (the single-page layout fired ~23 calls on open, close to
// the API's burst limit of 30).
const SECTION_DATA: Record<DeviceSectionId, { params?: true; health?: true; jobs?: true; credentials?: true; uploads?: true }> = {
  // The overview reads a dozen named parameters for its health row, not
  // the whole cache.
  overview: { jobs: true, health: true },
  wifi: {},
  cellular: { params: true },
  connectivity: { credentials: true },
  diagnostics: { params: true, jobs: true, credentials: true },
  firmware: { uploads: true },
  parameters: { params: true, jobs: true },
  ownership: {},
  remote: {},
};

/**
 * The device workspace (docs/CONSOLE-UX-PROPOSAL-2026-10-30.md §2): a
 * header with identity, state and the common actions, sub-navigation, and
 * the tools of one sub-page.
 */
export function DeviceDetail({ id, section, onClose }: { id: string; section: DeviceSectionId; onClose: () => void }) {
  const navigate = useNavigate();
  const { role } = useAuth();
  const writable = canWrite(role);
  const [editingSubscriber, setEditingSubscriber] = useState(false);
  const [device, setDevice] = useState<Device | null>(null);
  const [params, setParams] = useState<ParameterCache>({});
  const [jobs, setJobs] = useState<Job[]>([]);
  const [credentials, setCredentials] = useState<Credential[]>([]);
  const [uploads, setUploads] = useState<UploadedFile[]>([]);
  const [firmwareImages, setFirmwareImages] = useState<FirmwareImage[]>([]);
  const [firmwareImageId, setFirmwareImageId] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const busyRef = useRef(busy);
  useEffect(() => {
    busyRef.current = busy;
  }, [busy]);
  const [pingHost, setPingHost] = useState("");
  const [tracerouteHost, setTracerouteHost] = useState("");
  const [captureProtocol, setCaptureProtocol] = useState<"CWMP" | "USP">("CWMP");
  const [objectPath, setObjectPath] = useState("");
  const [scheduleDelay, setScheduleDelay] = useState(3600);
  const [attrSetPath, setAttrSetPath] = useState("");
  const [attrNotification, setAttrNotification] = useState(2);
  const [attrGetPaths, setAttrGetPaths] = useState("");
  const [historyPath, setHistoryPath] = useState<string | null>(null);
  const [historyEntries, setHistoryEntries] = useState<ParameterHistoryEntry[]>([]);
  const [historyLoading, setHistoryLoading] = useState(false);
  // Discovered names -> writable, for the parameter browser's RW marks/filter.
  const [paramNames, setParamNames] = useState<Record<string, boolean> | null>(null);
  // null until loaded (or if the read fails): controls stay enabled and the
  // server's own 409 still gates the request.
  const [diagCaps, setDiagCaps] = useState<DiagnosticsCapabilities | null>(null);
  const [tagsInput, setTagsInput] = useState("");
  const [tagsDirty, setTagsDirty] = useState(false);
  const tagsDirtyRef = useRef(tagsDirty);
  useEffect(() => {
    tagsDirtyRef.current = tagsDirty;
  }, [tagsDirty]);
  const [labelInput, setLabelInput] = useState("");
  const [labelDirty, setLabelDirty] = useState(false);
  const labelDirtyRef = useRef(labelDirty);
  useEffect(() => {
    labelDirtyRef.current = labelDirty;
  }, [labelDirty]);
  const [locationInput, setLocationInput] = useState("");
  // Kept as strings so a half-typed "-25." doesn't get coerced to a number
  // mid-keystroke; parsed and validated once, on save.
  const [latInput, setLatInput] = useState("");
  const [lonInput, setLonInput] = useState("");
  const [locationDirty, setLocationDirty] = useState(false);
  const locationDirtyRef = useRef(locationDirty);
  useEffect(() => {
    locationDirtyRef.current = locationDirty;
  }, [locationDirty]);

  const load = useCallback(
    async (background = false) => {
      if (background && busyRef.current) return;
      if (!background) setError(null);
      try {
        const needs = SECTION_DATA[section];
        const [d, p, j, c, u] = await Promise.all([
          api.getDevice(id),
          needs.params ? api.getDeviceParameters(id) : needs.health ? api.getDeviceParametersByName(id, HEALTH_PATHS).catch(() => null) : null,
          needs.jobs ? api.listDeviceJobs(id) : null,
          needs.credentials ? api.listDeviceCredentials(id) : null,
          needs.uploads ? api.listDeviceUploads(id) : null,
        ]);
        setDevice(d);
        if (p) setParams(p.parameters);
        if (j) setJobs(j.items);
        if (c) setCredentials(c.items);
        if (u) setUploads(u.items);
        if (!tagsDirtyRef.current) setTagsInput((d.tags ?? []).join(", "));
        if (!labelDirtyRef.current) setLabelInput(d.label ?? "");
        if (!locationDirtyRef.current) {
          setLocationInput(d.location ?? "");
          setLatInput(d.latitude == null ? "" : String(d.latitude));
          setLonInput(d.longitude == null ? "" : String(d.longitude));
        }
        setError(null);
      } catch (e) {
        if (!background) setError(e instanceof ApiError ? `${e.status}: ${e.message}` : "Failed to load device detail");
      }
    },
    [id, section],
  );

  useEffect(() => {
    load();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [id, section]);

  // Discovery evidence changes only when discovery reruns; fetch it once per
  // device rather than on every 5-second poll.
  useEffect(() => {
    setParamNames(null);
    api.getParameterNames(id).then(
      (r) => setParamNames(r.names && Object.keys(r.names).length > 0 ? r.names : null),
      () => setParamNames(null),
    );
  }, [id]);
  useEffect(() => {
    setDiagCaps(null);
    if (section !== "diagnostics") return;
    api.getDiagnosticsCapabilities(id).then(setDiagCaps, () => setDiagCaps(null));
  }, [id, section]);
  const pingUnsupported = unsupportedReason(diagCaps?.ping);
  const tracerouteUnsupported = unsupportedReason(diagCaps?.traceroute);

  // The image catalogue is small and slow-changing, so it's fetched once
  // per panel rather than on every poll like the device state above.
  useEffect(() => {
    if (section !== "firmware") return;
    api.listFirmwareImages().then(
      (r) => setFirmwareImages(r.items),
      () => {}, // the push control just stays empty if this fails
    );
  }, [section]);

  // Preselect the image built for this exact vendor/model so the common
  // case is one click, without hiding the others — pushing a different
  // build is sometimes precisely the point when reproducing a report.
  useEffect(() => {
    if (firmwareImageId || firmwareImages.length === 0 || !device) return;
    const match = firmwareImages.find(
      (i) =>
        i.vendor.toLowerCase() === device.manufacturer.toLowerCase() &&
        i.model.toLowerCase() === device.product_class.toLowerCase(),
    );
    setFirmwareImageId((match ?? firmwareImages[0]).id);
  }, [device, firmwareImages, firmwareImageId]);

  const [live, setLive] = useLive(() => load(true), 5000);
  const mesh = useMeshTopology(device);
  const satellite = isMeshSatellite(device);
  const meshGatewayName = device ? gatewayName(mesh.gateway, device) : "";

  async function withBusy(fn: () => Promise<string>) {
    setBusy(true);
    try {
      const msg = await fn();
      toast(msg, "success");
      await load();
    } catch (e) {
      toast(e instanceof ApiError ? `${e.status}: ${e.message}` : "Action failed", "error");
    } finally {
      setBusy(false);
    }
  }

  const handleConnectionRequest = () =>
    withBusy(async () => {
      const res = await api.createConnectionRequest(id, 30);
      return `Queued ${res.command_key} (${res.reachability.connection_request_mode}: ${res.reachability.recommendation})`;
    });

  const handleRefreshCellular = () =>
    withBusy(async () => {
      const res = await api.refreshCellularDiagnostics(id);
      return `Queued ${res.command_key} — matched vendor ${res.matched_vendor || "(generic fallback)"}, ${res.parameters.length} parameters`;
    });

  const handleSaveTags = () =>
    withBusy(async () => {
      const tags = tagsInput
        .split(",")
        .map((t) => t.trim())
        .filter(Boolean);
      await api.updateDeviceTags(id, tags);
      setTagsDirty(false);
      return `Tags saved: ${tags.length === 0 ? "(none)" : tags.join(", ")}`;
    });

  const handleSaveLabel = () =>
    withBusy(async () => {
      await api.updateDeviceLabel(id, labelInput.trim());
      setLabelDirty(false);
      return `Name saved: ${labelInput.trim() || "(cleared)"}`;
    });

  const handleSaveLocation = () =>
    withBusy(async () => {
      const lat = latInput.trim();
      const lon = lonInput.trim();
      // Mirror the server rule rather than round-tripping a 400: a lone
      // coordinate cannot be plotted, so it is rejected here too.
      if ((lat === "") !== (lon === "")) {
        throw new ApiError(400, "Enter both latitude and longitude, or leave both blank");
      }
      let latitude: number | null = null;
      let longitude: number | null = null;
      if (lat !== "") {
        latitude = Number(lat);
        longitude = Number(lon);
        if (!Number.isFinite(latitude) || latitude < -90 || latitude > 90) {
          throw new ApiError(400, "Latitude must be a number between -90 and 90");
        }
        if (!Number.isFinite(longitude) || longitude < -180 || longitude > 180) {
          throw new ApiError(400, "Longitude must be a number between -180 and 180");
        }
      }
      await api.updateDeviceLocation(id, locationInput.trim(), latitude, longitude);
      setLocationDirty(false);
      const where = latitude === null ? "no map fix" : `${latitude}, ${longitude}`;
      return `Location saved: ${locationInput.trim() || "(none)"} (${where})`;
    });

  const handlePing = () =>
    withBusy(async () => {
      if (!pingHost.trim()) throw new ApiError(400, "Host cannot be empty");
      const res = await api.createDiagnosticsPing(id, pingHost.trim());
      return `Ping queued: ${res.command_key}${skippedNote(res.skipped_inputs)} — result read on the device's next session, watch Recent jobs`;
    });

  const handleTraceroute = () =>
    withBusy(async () => {
      if (!tracerouteHost.trim()) throw new ApiError(400, "Host cannot be empty");
      const res = await api.createDiagnosticsTraceroute(id, tracerouteHost.trim());
      return `Traceroute queued: ${res.command_key}${skippedNote(res.skipped_inputs)} — result read on the device's next session, watch Recent jobs`;
    });

  const handleStartCapture = () =>
    withBusy(async () => {
      const session = await api.startDeviceCapture(id, captureProtocol);
      navigate(`/captures?open=${session.id}`);
      return `Capture started: ${session.id}`;
    });

  const handleStartCWMPTrace = () =>
    withBusy(async () => {
      const session = await api.startDeviceCapture(id, "CWMP");
      navigate(`/captures?open=${session.id}`);
      return `CWMP capture started: ${session.id}`;
    });

  const handleDiscoverParameters = () =>
    withBusy(async () => {
      const res = await api.discoverParameters(id);
      return `Parameter discovery queued: ${res.command_key}`;
    });

  const handleRefreshWifiClients = () =>
    withBusy(async () => {
      const res = await api.refreshWifiClients(id);
      return `Queued ${res.command_key} — reading the WiFi AccessPoint subtree`;
    });

  const handleAddObject = () =>
    withBusy(async () => {
      const path = objectPath.trim();
      if (!path.endsWith(".")) throw new ApiError(400, 'Object path must end in "." (e.g. Device.WiFi.SSID.)');
      const res = await api.addObject(id, path);
      setObjectPath("");
      return `AddObject queued: ${res.command_key} — watch Recent jobs for the new instance number`;
    });

  const handleDeleteObject = async () => {
    const path = objectPath.trim();
    if (!path.endsWith(".")) {
      toast('Object path must end in "." (e.g. Device.WiFi.SSID.3.)', "error");
      return;
    }
    if (!(await confirmDialog(`Delete object instance "${path}" from this device? This cannot be undone.`))) return;
    withBusy(async () => {
      const res = await api.deleteObject(id, path);
      setObjectPath("");
      return `DeleteObject queued: ${res.command_key}`;
    });
  };

  const handleScheduleInform = () =>
    withBusy(async () => {
      const res = await api.scheduleInform(id, scheduleDelay);
      return `ScheduleInform queued: ${res.command_key} — device will check in again in ${scheduleDelay}s`;
    });

  const handleSetParameterAttribute = () =>
    withBusy(async () => {
      const path = attrSetPath.trim();
      if (!path) throw new ApiError(400, "Parameter path cannot be empty");
      const res = await api.setParameterAttributes(id, [{ name: path, notification: attrNotification }]);
      setAttrSetPath("");
      return `SetParameterAttributes queued: ${res.command_key} — notification level ${attrNotification} for ${path}`;
    });

  const handleGetParameterAttributes = () =>
    withBusy(async () => {
      const paths = attrGetPaths.split(",").map((p) => p.trim()).filter(Boolean);
      if (paths.length === 0) throw new ApiError(400, "At least one path is required");
      const res = await api.getParameterAttributes(id, paths);
      return `GetParameterAttributes queued: ${res.command_key} — watch Recent jobs for the result`;
    });

  const handleRequestUpload = (fileType: string) =>
    withBusy(async () => {
      const res = await api.createUpload(id, fileType);
      return `Upload requested: ${res.command_key} — file lands on receipt once the CPE pushes it`;
    });

  const handleFirmwarePush = async () => {
    const img = firmwareImages.find((i) => i.id === firmwareImageId);
    if (!img) return;
    // Same class of action as a reboot or factory reset — it interrupts
    // service and, on a device the ACS can only reach when it checks in,
    // is awkward to undo.
    if (
      !(await confirmDialog(
        `Push ${img.vendor} ${img.model} v${img.version} (${img.channel}) to ${device?.oui_serial}? ` +
          `The device downloads and applies it, then reboots.`,
      ))
    ) {
      return;
    }
    return withBusy(async () => {
      const res = await api.createFirmwareDownload(id, firmwareImageId);
      return `Firmware download queued: ${res.command_key} — the device applies it and reboots on its next contact`;
    });
  };

  async function handleDownloadUpload(u: UploadedFile) {
    try {
      await api.downloadUpload(u.id, u.filename);
    } catch (e) {
      toast(e instanceof ApiError ? e.message : "Failed to download the uploaded file", "error");
    }
  }

  async function toggleHistory(path: string) {
    if (historyPath === path) {
      setHistoryPath(null);
      return;
    }
    setHistoryPath(path);
    setHistoryLoading(true);
    try {
      const res = await api.getParameterHistory(id, path);
      setHistoryEntries(res.items);
    } catch (e) {
      toast(e instanceof ApiError ? e.message : "Failed to load parameter history", "error");
      setHistoryEntries([]);
    } finally {
      setHistoryLoading(false);
    }
  }

  // The panel under an opened parameter row. Every ParameterBrowser on this
  // page uses it: a row says "history", so clicking it has to open one.
  const renderHistory = () => (
    <div style={{ padding: "0.4rem 0 0.6rem 0.75rem", borderBottom: "1px solid var(--border)" }}>
      {historyLoading ? (
        <span className="dim" style={{ fontSize: "0.76rem" }}>Loading history…</span>
      ) : historyEntries.length === 0 ? (
        <span className="dim" style={{ fontSize: "0.76rem" }}>No recorded changes yet — history only records when a value actually changes.</span>
      ) : (
        historyEntries.map((entry, i) => (
          <div key={i} style={{ display: "flex", justifyContent: "space-between", fontSize: "0.76rem", fontFamily: "var(--font-mono)", padding: "0.15rem 0" }}>
            <span>{entry.value}</span>
            <span className="dim">{entry.source} · {timeAgo(entry.recorded_at)}</span>
          </div>
        ))
      )}
    </div>
  );

  const handleReboot = async () => {
    // A mesh satellite comes back only once its backhaul rejoins (8–11 min
    // for a Beacon 3.1 in the field test, once needing manual recovery).
    if (satellite && !(await confirmDialog(`Reboot ${device?.label || device?.oui_serial}?\n\n${satelliteRebootWarning(meshGatewayName)}`))) return;
    return withBusy(async () => {
      const res = await api.rebootDevice(id);
      return `Reboot queued: ${res.command_key} — watch for a fresh Inform once it comes back up`;
    });
  };

  const handleFactoryReset = async () => {
    const meshWarning = satellite ? `\n\n${satelliteRebootWarning(meshGatewayName)} A reset satellite may also need re-pairing with the gateway.` : "";
    if (!(await confirmDialog(`Factory reset ${device?.oui_serial}? This wipes the device back to defaults and cannot be undone.${meshWarning}`))) return;
    withBusy(async () => {
      const res = await api.factoryResetDevice(id);
      return `Factory reset queued: ${res.command_key}`;
    });
  };

  const handleRotateCredential = () =>
    withBusy(async () => {
      const cred = await api.rotateDeviceCredential(id, "CONNECTION_REQUEST");
      return `Connection Request rotation queued: v${cred.version} (${cred.command_key}) — activate once the job shows SUCCESS`;
    });

  const handleRotateCWMPDigestCredential = () =>
    withBusy(async () => {
      const cred = await api.rotateDeviceCredential(id, "CWMP_DIGEST");
      return `CWMP Digest rotation queued: v${cred.version} (${cred.command_key}) — it becomes ACTIVE only after the device reconnects with the new credential and matching identity`;
    });

  const handleActivateCredential = (credentialId: string) =>
    withBusy(async () => {
      const cred = await api.activateDeviceCredential(id, credentialId);
      return `v${cred.version} is now ACTIVE`;
    });

  const handleRevokeCredential = (credentialId: string) =>
    withBusy(async () => {
      const cred = await api.revokeDeviceCredential(id, credentialId);
      return `v${cred.version} REVOKED`;
    });

  if (error) {
    return (
      <div className="split">
        <div className="panel">
          <h3>
            Device
            <button className="close-detail" onClick={onClose} title="Back to all devices" aria-label="Back to all devices">✕</button>
          </h3>
          <div className="banner error">{error}</div>
        </div>
      </div>
    );
  }

  if (!device) {
    return <div className="loading">Loading device…</div>;
  }

  const paramEntries = Object.entries(params);
  const cellularParams = Object.fromEntries(paramEntries.filter(([path]) => path.startsWith("Device.Cellular.")));
  const cwmpDigestCredentials = credentials.filter((credential) => credential.credential_type === "CWMP_DIGEST");
  const connectionRequestCredentials = credentials.filter((credential) => credential.credential_type === "CONNECTION_REQUEST");
  const caps = deviceCapabilities(paramNames, satellite);
  const navItems = visibleSections(caps).map((s) => ({
    id: s.id,
    label: s.label,
    to: devicePath(id, s.id),
    group: s.advanced ? "Advanced" : undefined,
  }));

  const recentJobs = (
    <div className="panel">
      <h3>Recent jobs</h3>
        {jobs.length === 0 ? (
          <p style={{ color: "var(--ink-faint)", fontSize: "0.84rem", margin: 0 }}>No jobs queued for this device yet.</p>
        ) : (
          jobs.slice(0, 8).map((j) => (
            <div className="param-row" key={j.command_key}>
              <span className="path">
                {j.command_key} <span style={{ color: "var(--ink-faint)" }} title={j.type}>· {plainLabel(j.type)}</span>
              </span>
              <span>
                <StatusBadge value={j.status} />
              </span>
              {j.fault_string && <span className="src">{j.fault_string}</span>}
              {j.result_detail?.instance_number !== undefined && (
                <span className="src">new instance: {j.result_detail.instance_number}</span>
              )}
              {j.type === "GET_PARAMETER_ATTRIBUTES" && j.result_detail && Object.keys(j.result_detail).length > 0 && (
                <span className="src">
                  {Object.entries(j.result_detail)
                    .map(([path, attr]) => `${path}=${(attr as { notification?: number })?.notification ?? "?"}`)
                    .join(", ")}
                </span>
              )}
            </div>
          ))
        )}
    </div>
  );

  return (
    <div className="device-workspace">
      <header className="panel device-head">
        <div className="device-head-top">
          <div>
            <h2 className="device-title">
              {device.subscriber?.vip && <VipBadge />} {device.label || device.subscriber?.subscriber_name || device.oui_serial}
            </h2>
            <p className="device-sub">
              {device.manufacturer} {device.product_class} · <span className="mono">{device.serial_number}</span>
              {device.last_inform_at && <> · last inform {timeAgo(device.last_inform_at)}</>}
            </p>
            {device.subscriber?.account_id && (
              <p className="device-sub">
                {device.subscriber.display_name}
                {canManage(role) && (
                  <>
                    {" "}
                    <button className="btn sm" onClick={() => setEditingSubscriber(true)}>
                      Edit subscriber
                    </button>
                  </>
                )}
              </p>
            )}
            {editingSubscriber && device.subscriber?.account_id && (
              <SubscriberProfileEditor
                accountId={device.subscriber.account_id}
                accountCustomerId={device.subscriber.account_customer_id ?? null}
                onClose={() => setEditingSubscriber(false)}
                onSaved={() => {
                  setEditingSubscriber(false);
                  void load();
                }}
              />
            )}
          </div>
          <div className="device-head-actions">
            <button
              className={`btn live-toggle ${live ? "on" : ""}`}
              onClick={() => setLive((l) => !l)}
              title={live ? "Auto-refreshing every 5s — click to pause" : "Auto-refresh paused — click to resume"}
            >
              <span className="live-dot" /> {live ? "Live" : "Paused"}
            </button>
            <button className="btn primary" onClick={handleConnectionRequest} disabled={busy || !writable}>
              Connection Request
            </button>
            <button
              className="btn"
              onClick={handleReboot}
              disabled={busy || !writable}
              title={satellite ? "Queues Reboot — a mesh satellite returns only after its backhaul rejoins (8–11 min in testing)" : "Queues Reboot — the device drops and reconnects"}
            >
              Reboot
            </button>
            <button className="btn danger" onClick={handleFactoryReset} disabled={busy || !writable} title="Queues FactoryReset — wipes the device back to defaults">
              Factory reset
            </button>
            <button className="close-detail" onClick={onClose} title="Back to all devices" aria-label="Back to all devices">
              ✕
            </button>
          </div>
        </div>
        <div className="device-head-badges">
          <StatusBadge value={device.online_status} />
          <StatusBadge value={device.connection_request_mode} />
          {satellite ? (
            <span className="dim">
              Satellite of {mesh.gateway ? <Link to={deviceLink(mesh.gateway.id)}>{meshGatewayName}</Link> : meshGatewayName}
            </span>
          ) : (
            mesh.satellites.length > 0 && (
              <span className="dim">
                {mesh.satellites.length} mesh satellite{mesh.satellites.length === 1 ? "" : "s"}
              </span>
            )
          )}
        </div>
        {satellite && (
          <p className="dim" role="note" style={{ fontSize: "0.76rem", margin: "0.5rem 0 0" }}>
            {satelliteReachabilityNote(device, meshGatewayName)}
          </p>
        )}
      </header>

      <SubNav label="Device sections" items={navItems} current={section} />

      <div className="device-content split two-col">
        {section === "overview" && (
          <>
            <DeviceHealthRow device={device} health={deviceHealth(params)} lastJob={jobs[0]} />
            <div className="panel">
              <h3>Identity</h3>
              <dl className="kv">
                <dt>Identity (oui_serial)</dt>
                <dd className="mono">{device.oui_serial}</dd>
                <dt>Manufacturer / Model</dt>
                <dd style={{ fontFamily: "var(--font-ui)" }}>
                  {device.manufacturer} {device.product_class}
                </dd>
                <dt>Serial number</dt>
                <dd>{device.serial_number}</dd>
                <dt>Online status</dt>
                <dd><StatusBadge value={device.online_status} /></dd>
                <dt>Data model root</dt>
                <dd>{device.data_model_root}</dd>
                <dt>Connection Request URL</dt>
                <dd>{device.connection_request_url ?? "unknown — awaiting an Inform with this parameter"}</dd>
                <dt>Reachability mode</dt>
                <dd><StatusBadge value={device.connection_request_mode} /></dd>
                <dt>Last connection request</dt>
                <dd>
                  {device.last_connection_request_status
                    ? `${device.last_connection_request_status} · ${timeAgo(device.last_connection_request_at)}`
                    : "never attempted"}
                </dd>
              </dl>
              {!caps.discovered && (
                <div className="banner info" style={{ marginTop: "0.8rem" }}>
                  This device's data model has not been discovered yet, so every sub-page is offered until the ACS knows what it supports.{" "}
                  <button className="btn sm" onClick={handleDiscoverParameters} disabled={busy || !writable}>
                    Discover capabilities
                  </button>
                </div>
              )}
            </div>
            <MeshTopology device={device} mesh={mesh} />
            {recentJobs}
          </>
        )}

        {section === "wifi" && (
          <>
            <div className="panel">
              <h3>Networks</h3>
              {satellite ? (
                // No Device.WiFi tree over CWMP on a satellite: the mesh SSIDs are
                // set on the gateway and propagated by EasyMesh.
                <p className="muted">Wi-Fi name and password for this mesh are set on its gateway ({meshGatewayName}).</p>
              ) : (
                <WiFiNetworksPanel deviceId={id} writable={writable} />
              )}
              <div className="form-row">
                {satellite ? (
                  // A satellite has no Device.WiFi tree of its own: its clients are
                  // reported by the gateway's EasyMesh controller.
                  mesh.gateway ? (
                    <Link className="btn" to={deviceLink(mesh.gateway.id)} style={{ width: "100%", justifyContent: "center" }}>
                      Refresh WiFi clients on {meshGatewayName}
                    </Link>
                  ) : (
                    <span className="dim" style={{ fontSize: "0.78rem" }}>
                      WiFi clients of this mesh are reported by its gateway ({meshGatewayName}), not by the satellite.
                    </span>
                  )
                ) : (
                  <button className="btn" onClick={handleRefreshWifiClients} disabled={busy || !writable} style={{ width: "100%", justifyContent: "center" }}>
                    Refresh WiFi clients
                  </button>
                )}
              </div>
            </div>
            <WiFiInsights deviceId={id} satelliteOf={satellite ? meshGatewayName : undefined} />
          </>
        )}

        {section === "cellular" && (
          <>
            <SimPanel deviceId={id} role={role} writable={writable} />
            <SignalPanel deviceId={id} />
            <div className="panel">
              <h3>
                Cellular parameters
                <button className="btn sm" onClick={handleRefreshCellular} disabled={busy || !writable}>
                  Refresh cellular diagnostics
                </button>
              </h3>
              {Object.keys(cellularParams).length === 0 ? (
                <p className="dim" style={{ fontSize: "0.82rem", margin: 0 }}>
                  No cellular values read yet. Refresh cellular diagnostics to read signal, cell and SIM state.
                </p>
              ) : (
                <ParameterBrowser params={cellularParams} writable={paramNames} selectedPath={historyPath} onSelect={toggleHistory} renderDetail={renderHistory} />
              )}
            </div>
          </>
        )}

        {section === "connectivity" && (
          <>
            <ConnectivityTimeline deviceId={id} />
            <div className="panel">
              <h3>Connection Request</h3>
              <dl className="kv">
                <dt>Connection Request URL</dt>
                <dd>{device.connection_request_url ?? "unknown — awaiting an Inform with this parameter"}</dd>
                <dt>Reachability mode</dt>
                <dd><StatusBadge value={device.connection_request_mode} /></dd>
                <dt>Last connection request</dt>
                <dd>
                  {device.last_connection_request_status
                    ? `${device.last_connection_request_status} · ${timeAgo(device.last_connection_request_at)}`
                    : "never attempted"}
                </dd>
              </dl>
              <div className="form-row">
                <input
                  type="number"
                  aria-label="Schedule inform delay (seconds)"
                  min={60}
                  value={scheduleDelay}
                  onChange={(e) => setScheduleDelay(Number(e.target.value))}
                  disabled={busy || !writable}
                  style={{ maxWidth: "8rem" }}
                />
                <button
                  className="btn"
                  onClick={handleScheduleInform}
                  disabled={busy || !writable || scheduleDelay < 1}
                  title="Tells the device to Inform again after this many seconds, independent of its periodic interval"
                >
                  Schedule Inform
                </button>
              </div>
            </div>
            <XmppPanel deviceId={id} writable={writable} />
            <div className="panel">
              <h3>Device authentication credentials</h3>

              <div style={{ display: "flex", alignItems: "center", justifyContent: "space-between", gap: "0.5rem", marginBottom: "0.45rem" }}>
                <strong style={{ fontSize: "0.82rem" }}>CPE → ACS Digest</strong>
                <button className="btn sm" onClick={handleRotateCWMPDigestCredential} disabled={busy || !writable}>
                  Rotate CPE Digest
                </button>
              </div>
              {cwmpDigestCredentials.length === 0 ? (
                <p className="dim" style={{ fontSize: "0.78rem", marginTop: 0 }}>
                  This device has no credential of its own yet. One is created at first contact and becomes active when the device reconnects with it.
                </p>
              ) : (
                cwmpDigestCredentials.map((credential) => (
                  <div className="param-row" key={credential.id}>
                    <span className="path">
                      v{credential.version} <span style={{ color: "var(--ink-faint)" }}>· {credential.username}</span>
                    </span>
                    <span style={{ display: "flex", alignItems: "center", gap: "0.4rem" }}>
                      <StatusBadge value={credential.status} />
                      {(credential.status === "GRACE" || credential.status === "PENDING") && (
                        <button className="btn" onClick={() => handleRevokeCredential(credential.id)} disabled={busy || !writable}>
                          Revoke
                        </button>
                      )}
                    </span>
                    {credential.status === "PENDING" && (
                      <span className="src">Waiting for a matching authenticated Inform — manual activation is intentionally disabled.</span>
                    )}
                  </div>
                ))
              )}

              <div style={{ borderTop: "1px solid var(--border)", margin: "0.9rem 0 0.75rem" }} />

              <div style={{ display: "flex", alignItems: "center", justifyContent: "space-between", gap: "0.5rem", marginBottom: "0.45rem" }}>
                <strong style={{ fontSize: "0.82rem" }}>ACS → CPE Connection Request</strong>
                <button className="btn sm" onClick={handleRotateCredential} disabled={busy || !writable}>
                  Rotate CR credential
                </button>
              </div>
              {connectionRequestCredentials.length === 0 ? (
                <p className="dim" style={{ fontSize: "0.78rem", margin: 0 }}>
                  No per-device Connection Request credential — the worker will use the configured shared ACS_CONNECTION_REQUEST_USERNAME/PASSWORD fallback until you rotate one.
                </p>
              ) : (
                connectionRequestCredentials.map((credential) => (
                  <div className="param-row" key={credential.id}>
                    <span className="path">
                      v{credential.version} <span style={{ color: "var(--ink-faint)" }}>· {credential.username}</span>
                    </span>
                    <span style={{ display: "flex", alignItems: "center", gap: "0.4rem" }}>
                      <StatusBadge value={credential.status} />
                      {credential.status === "PENDING" && (
                        <button className="btn" onClick={() => handleActivateCredential(credential.id)} disabled={busy || !writable}>
                          Activate
                        </button>
                      )}
                      {(credential.status === "GRACE" || credential.status === "PENDING") && (
                        <button className="btn" onClick={() => handleRevokeCredential(credential.id)} disabled={busy || !writable}>
                          Revoke
                        </button>
                      )}
                    </span>
                  </div>
                ))
              )}
            </div>
            <VPNTunnel id={id} writable={writable} />
          </>
        )}

        {section === "diagnostics" && (
          <>
            <DeviceOnboardingPanel
              device={device}
              params={params}
              jobs={jobs}
              credentials={credentials}
              writable={writable}
              busy={busy}
              onStartCWMPTrace={handleStartCWMPTrace}
              onDiscoverParameters={handleDiscoverParameters}
              onTestConnectionRequest={handleConnectionRequest}
              onRefreshCellular={handleRefreshCellular}
              onOpenCaptures={() => navigate("/captures")}
            />
            <div className="panel">
              <h3>Diagnostics</h3>
              <div className="form-row" style={{ marginTop: 0 }}>
                <input aria-label="Ping host (e.g. 8.8.8.8)"
                  placeholder="Ping host (e.g. 8.8.8.8)"
                  value={pingHost}
                  onChange={(e) => setPingHost(e.target.value)}
                  disabled={busy || !writable || pingUnsupported !== null}
                />
                <button className="btn" onClick={handlePing} disabled={busy || !writable || !pingHost.trim() || pingUnsupported !== null}
                  title={pingUnsupported ?? undefined}>
                  Ping
                </button>
              </div>
              {pingUnsupported && <p style={{ color: "var(--ink-faint)", fontSize: "0.76rem", margin: "0.3rem 0 0" }}>Ping unavailable: {pingUnsupported}</p>}
              <div className="form-row">
                <input aria-label="Traceroute host"
                  placeholder="Traceroute host"
                  value={tracerouteHost}
                  onChange={(e) => setTracerouteHost(e.target.value)}
                  disabled={busy || !writable || tracerouteUnsupported !== null}
                />
                <button className="btn" onClick={handleTraceroute} disabled={busy || !writable || !tracerouteHost.trim() || tracerouteUnsupported !== null}
                  title={tracerouteUnsupported ?? undefined}>
                  Traceroute
                </button>
              </div>
              {tracerouteUnsupported && <p style={{ color: "var(--ink-faint)", fontSize: "0.76rem", margin: "0.3rem 0 0" }}>Traceroute unavailable: {tracerouteUnsupported}</p>}
              <p style={{ color: "var(--ink-faint)", fontSize: "0.76rem", marginTop: "0.6rem", marginBottom: 0 }}>
                The device runs Ping/Traceroute after the current session and reports back on its next Inform (8 DIAGNOSTICS COMPLETE) — watch Recent jobs for the outcome; results land in the parameter cache (Parameters) under Device.IP.Diagnostics.*.
              </p>
            </div>
            <div className="panel">
              <h3>Session capture</h3>
              <div className="form-row" style={{ marginTop: 0 }}>
                <label className="field">
                  <span>Protocol</span>
                  <select
                    value={captureProtocol}
                    onChange={(event) => setCaptureProtocol(event.target.value as "CWMP" | "USP")}
                    disabled={busy || !writable}
                  >
                    <option value="CWMP">CWMP</option>
                    <option value="USP">USP</option>
                  </select>
                </label>
                <button className="btn primary capture-start" onClick={handleStartCapture} disabled={busy || !writable}>
                  Start capture
                </button>
              </div>
              <p style={{ color: "var(--ink-faint)", fontSize: "0.76rem", marginTop: "0.6rem", marginBottom: 0 }}>
                Records this device's real session traffic for troubleshooting — redacted, capped at 30 minutes, and viewable from Captures.
              </p>
            </div>
          </>
        )}

        {section === "firmware" && (
          <>
            <div className="panel">
              <h3>Push firmware</h3>
              <p className="dim" style={{ marginTop: 0, fontSize: "0.8rem" }}>
                Sends one image to this device only. For many devices, use a rollout (Configuration → Rollouts).
              </p>
              {firmwareImages.length === 0 ? (
                <p className="dim" style={{ fontSize: "0.8rem", margin: 0 }}>
                  No firmware images uploaded yet — add one on the Rollouts screen.
                </p>
              ) : (
                <div className="form-row" style={{ marginTop: 0 }}>
                  <select
                    className="chip"
                    aria-label="Firmware image"
                    value={firmwareImageId}
                    onChange={(e) => setFirmwareImageId(e.target.value)}
                    disabled={busy || !writable}
                    style={{ flex: 1 }}
                  >
                    {firmwareImages.map((img) => (
                      <option key={img.id} value={img.id}>
                        {img.vendor} {img.model} v{img.version} ({img.channel})
                      </option>
                    ))}
                  </select>
                  <button
                    className="btn danger"
                    onClick={handleFirmwarePush}
                    disabled={busy || !writable || !firmwareImageId}
                    title="Queues FIRMWARE_DOWNLOAD — the device applies it and reboots"
                  >
                    Push to this device
                  </button>
                </div>
              )}
            </div>
            <div className="panel">
              <h3>Upload from device</h3>
              <div style={{ display: "flex", gap: "0.5rem", flexWrap: "wrap" }}>
                <button className="btn" onClick={() => handleRequestUpload("1 Vendor Configuration File")} disabled={busy || !writable}>
                  Request config backup
                </button>
                <button className="btn" onClick={() => handleRequestUpload("2 Vendor Log File")} disabled={busy || !writable}>
                  Request log file
                </button>
              </div>
              <p style={{ color: "var(--ink-faint)", fontSize: "0.76rem", marginTop: "0.6rem", marginBottom: uploads.length ? "0.6rem" : 0 }}>
                The CPE pushes the file back independently of this session, so a request stays PENDING until it arrives — this
                list refreshes with the rest of the panel.
              </p>

              {uploads.length > 0 && (
                <ul style={{ listStyle: "none", margin: 0, padding: 0 }}>
                  {uploads.map((u) => (
                    <li key={u.id} className="param-row">
                      <span className="path">
                        {u.filename ?? u.file_type}
                        <span className="src">
                          {u.file_type}
                          {u.file_size_bytes != null && ` · ${fmtBytes(u.file_size_bytes)}`}
                          {u.received_at ? ` · received ${timeAgo(u.received_at)}` : ` · requested ${timeAgo(u.created_at)}`}
                          {u.sha256 && ` · sha256 ${u.sha256.slice(0, 12)}…`}
                        </span>
                      </span>
                      <span style={{ display: "flex", alignItems: "center", gap: "0.4rem" }}>
                        <StatusBadge value={u.status} />
                        <button
                          className="btn sm"
                          disabled={u.status !== "RECEIVED" || !writable}
                          title={
                            !writable
                              ? "Downloading a device's file needs the upload permission"
                              : u.status === "RECEIVED"
                                ? "Download this file"
                                : "The CPE has not pushed this file yet"
                          }
                          onClick={() => handleDownloadUpload(u)}
                        >
                          Download
                        </button>
                      </span>
                    </li>
                  ))}
                </ul>
              )}
            </div>
          </>
        )}

        {section === "ownership" && (
          <>
            <DeviceSubscriberPanel device={device} canEdit={canManage(role)} onChanged={() => void load()} />
            <DeviceSale device={device} />
            <div className="panel">
              <h3>Device nickname, tags and location</h3>
              <p className="dim" style={{ margin: "0 0 0.5rem", fontSize: "0.78rem" }}>
                About the unit itself. The subscriber&apos;s name and address are under Subscriber above.
              </p>
              <div className="form-row">
                <input aria-label="Device nickname (shown instead of the identifier everywhere in the console)"
                  placeholder="Nickname for this unit, e.g. Lounge router or Upstairs mesh"
                  value={labelInput}
                  onChange={(e) => {
                    setLabelInput(e.target.value);
                    setLabelDirty(true);
                  }}
                  disabled={busy || !writable}
                />
                <button className="btn" onClick={handleSaveLabel} disabled={busy || !writable}>
                  Save nickname
                </button>
              </div>

              <div className="form-row">
                <input aria-label="Tags (comma-separated)"
                  placeholder="Tags (comma-separated)"
                  value={tagsInput}
                  onChange={(e) => {
                    setTagsInput(e.target.value);
                    setTagsDirty(true);
                  }}
                  disabled={busy || !writable}
                />
                <button className="btn" onClick={handleSaveTags} disabled={busy || !writable}>
                  Save tags
                </button>
              </div>

              <div className="form-row">
                <input aria-label="Location (e.g. Rack 4, POP-West)"
                  placeholder="Location (e.g. Rack 4, POP-West)"
                  value={locationInput}
                  onChange={(e) => {
                    setLocationInput(e.target.value);
                    setLocationDirty(true);
                  }}
                  disabled={busy || !writable}
                />
                <input aria-label="Latitude (optional, for the site map)"
                  placeholder="Latitude"
                  inputMode="decimal"
                  style={{ maxWidth: "9rem" }}
                  value={latInput}
                  onChange={(e) => {
                    setLatInput(e.target.value);
                    setLocationDirty(true);
                  }}
                  disabled={busy || !writable}
                />
                <input aria-label="Longitude (optional, for the site map)"
                  placeholder="Longitude"
                  inputMode="decimal"
                  style={{ maxWidth: "9rem" }}
                  value={lonInput}
                  onChange={(e) => {
                    setLonInput(e.target.value);
                    setLocationDirty(true);
                  }}
                  disabled={busy || !writable}
                />
                <button className="btn" onClick={handleSaveLocation} disabled={busy || !writable}>
                  Save location
                </button>
              </div>
            </div>
            <DeviceTenancy deviceId={id} customerId={device.customer_id} writable={writable} />
          </>
        )}

        {section === "parameters" && (
          <>
            <ReadParametersPanel deviceId={id} names={paramNames} writable={writable} />
            <div className="panel">
              <h3>Parameter cache{paramEntries.length === 0 ? " — empty" : ""}</h3>
              {paramEntries.length === 0 ? (
                <p style={{ color: "var(--ink-faint)", fontSize: "0.84rem", margin: 0 }}>
                  No parameters read from this device yet — the cache populates from Inform and GET_PARAMETER jobs.
                </p>
              ) : (
                <ParameterBrowser
                  params={params}
                  writable={paramNames}
                  selectedPath={historyPath}
                  onSelect={toggleHistory}
                  renderDetail={renderHistory}
                />
              )}
            </div>
            {recentJobs}
            <DeviceCompatibility id={id} writable={writable} />
            <div className="panel">
              <h3>Object management</h3>
              <div className="form-row" style={{ marginTop: 0 }}>
                <input aria-label="Object path, e.g. Device.WiFi.SSID"
                  placeholder="Object path, e.g. Device.WiFi.SSID."
                  value={objectPath}
                  onChange={(e) => setObjectPath(e.target.value)}
                  disabled={busy || !writable}
                />
                <button className="btn" onClick={handleAddObject} disabled={busy || !writable || !objectPath.trim()}>
                  Add
                </button>
                <button className="btn danger" onClick={handleDeleteObject} disabled={busy || !writable || !objectPath.trim()}>
                  Delete
                </button>
              </div>
              <p style={{ color: "var(--ink-faint)", fontSize: "0.76rem", marginTop: "0.6rem", marginBottom: 0 }}>
                Add creates a new instance under a parent path (e.g. <code>Device.WiFi.SSID.</code>) — the CPE assigns the instance number, shown once the job succeeds. Delete removes one specific instance (e.g. <code>Device.WiFi.SSID.3.</code>). Both must end in "."
              </p>
            </div>
            <div className="panel">
              <h3>Parameter attributes</h3>
              <div className="form-row" style={{ marginTop: 0 }}>
                <input aria-label="Parameter path to set, e.g. Device.DeviceInfo.SoftwareVersion"
                  placeholder="Parameter path to set, e.g. Device.DeviceInfo.SoftwareVersion"
                  value={attrSetPath}
                  onChange={(e) => setAttrSetPath(e.target.value)}
                  disabled={busy || !writable}
                />
                <select
                  aria-label="Notification level"
                  value={attrNotification}
                  onChange={(e) => setAttrNotification(Number(e.target.value))}
                  disabled={busy || !writable}
                  style={{ maxWidth: "9rem" }}
                >
                  <option value={0}>0 — off</option>
                  <option value={1}>1 — passive</option>
                  <option value={2}>2 — active</option>
                </select>
                <button className="btn" onClick={handleSetParameterAttribute} disabled={busy || !writable || !attrSetPath.trim()}>
                  Set
                </button>
              </div>
              <div className="form-row">
                <input aria-label="Paths to read, comma-separated"
                  placeholder="Paths to read, comma-separated"
                  value={attrGetPaths}
                  onChange={(e) => setAttrGetPaths(e.target.value)}
                  disabled={busy || !writable}
                />
                <button className="btn" onClick={handleGetParameterAttributes} disabled={busy || !writable || !attrGetPaths.trim()}>
                  Get
                </button>
              </div>
              <p style={{ color: "var(--ink-faint)", fontSize: "0.76rem", marginTop: "0.6rem", marginBottom: 0 }}>
                Configures whether the CPE actively Informs on a parameter's change (2), passively reports it on the next Inform anyway (1), or neither (0) — rather than the ACS having to poll for it. Get reads the current notification level back; the result appears inline in Recent jobs once the job succeeds.
              </p>
            </div>
          </>
        )}

        {section === "remote" && (
          <>
            <DeviceConsole id={id} writable={writable} />
            <RemoteShell id={id} writable={writable} />
            <DeviceWebGUI id={id} writable={writable} unreachableNote={satellite ? satelliteReachabilityNote(device, meshGatewayName) : undefined} />
          </>
        )}
      </div>
    </div>
  );
}
