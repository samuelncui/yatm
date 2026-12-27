import { t } from "@lingui/core/macro";
import { Feedback } from "@/components/feedback";
import { useCallback, useEffect, useRef, useState } from "react";
import { Link, Route, Routes, useNavigate, useParams, useSearchParams } from "react-router";
import { Box, Button, Card, Chip, Stack, Tab, Table, TableBody, TableCell, TableContainer, TableHead, TableRow, Typography } from "@mui/material";
import { locationCli } from "@/api";
import { ActionRow } from "@/components/action-row";
import { SettingsLoading } from "@/components/settings-page";
import { Page } from "@/components/page";
import { PageTabs } from "@/components/page-navigation";
import { GetLocationResponse } from "@/entity";
import { contentTime } from "@/components/content-status";
import { LocationForm } from "@/components/location-form";
import { errorMessage } from "@/tools";
import { LocationEntryBrowser } from "@/components/location-entry-browser";
import { useActionDialog } from "@/components/action-dialog";
import { useLocationChoices } from "@/components/use-location-choices";
import { useAppStore } from "@/state/react";
import { removeLocation, saveLocation } from "@/state/locations";

export const LocationsBrowser = () => (
  <Routes>
    <Route index element={<LocationList />} />
    <Route path="new" element={<NewLocation />} />
    <Route path=":id" element={<LocationDetail />} />
  </Routes>
);

const LocationList = () => {
  const { locations, loading: catalogLoading, error, refresh } = useLocationChoices({ enabled: true });
  const [observations, setObservations] = useState<Record<string, GetLocationResponse>>({});
  const [accessErrors, setAccessErrors] = useState<Record<string, string>>({});
  const [checking, setChecking] = useState(false);
  const loading = catalogLoading || checking;
  const request = useRef(0);
  useEffect(() => {
    const pending = request;
    const sequence = ++pending.current;
    const check = async () => {
      setChecking(true);
      for (let offset = 0; offset < locations.length; offset += 20) {
        const page = locations.slice(offset, offset + 20);
        const checks = await Promise.allSettled(page.map((location) => locationCli.get({ id: location.id }).response));
        if (sequence !== request.current) return;
        const observations: Record<string, GetLocationResponse> = {};
        // An empty reason clears the one of an earlier check.
        const errors: Record<string, string> = {};
        checks.forEach((result, index) => {
          const id = String(page[index].id);
          if (result.status === "rejected") {
            errors[id] = errorMessage(result.reason, t`Could not check access`);
            return;
          }
          observations[id] = result.value;
          errors[id] = "";
        });
        setObservations((current) => ({ ...current, ...observations }));
        setAccessErrors((current) => ({ ...current, ...errors }));
      }
      setChecking(false);
    };
    void check();
    return () => {
      pending.current++;
    };
  }, [locations]);
  return (
    <Page title={t`Locations`}>
      <SettingsLoading loading={catalogLoading} />
      {error && <Feedback severity="error">{error}</Feedback>}
      <Card>
        <TableContainer>
          <Table aria-label={t`Locations`}>
            <TableHead>
              <TableRow>
                <TableCell>{t`Name / directory`}</TableCell>
                <TableCell>{t`Access`}</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {locations.map((location) => {
                const observed = observations[String(location.id)];
                const observation = observed?.accessibility;
                const accessError = accessErrors[String(location.id)];
                return (
                  <TableRow key={String(location.id)} hover>
                    <TableCell>
                      <Link to={String(location.id)}>{location.name}</Link>
                      {location.restoreTarget && <Chip label={t`Preferred`} sx={{ ml: 1 }} />}
                      <Typography variant="caption" color="textSecondary" component="div">
                        <code>{location.rootPath}</code>
                      </Typography>
                    </TableCell>
                    <TableCell>
                      <span title={accessError || observation?.error || (observation ? contentTime(observation.checkedAtNs || undefined) : "")}>
                        {!observation ? (accessError ? t`Check failed` : t`Not checked`) : observation.accessible ? t`Available` : t`Unavailable`}
                      </span>
                      {observation && accessError && (
                        <Typography variant="caption" color="textSecondary" component="div">
                          {t`Refresh failed`}
                        </Typography>
                      )}
                      {(accessError || observation?.error) && (
                        <Typography variant="caption" color="textSecondary" component="div" sx={{ overflowWrap: "anywhere" }}>
                          {(accessError || observation!.error).split("\n")[0]}
                        </Typography>
                      )}
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        </TableContainer>
      </Card>
      {!loading && !error && !locations.length && (
        <Typography variant="body2" color="textSecondary">
          {t`No locations.`}
        </Typography>
      )}
      <ActionRow>
        <Button component={Link} to="new" variant="contained">
          {t`Add location`}
        </Button>
        <Button disabled={loading} onClick={refresh}>
          {t`Refresh`}
        </Button>
      </ActionRow>
    </Page>
  );
};

const NewLocation = () => {
  const store = useAppStore();
  const navigate = useNavigate();
  return (
    <Page title={t`Add location`}>
      <LocationForm
        onCancel={() => navigate("/settings/locations")}
        onSaved={(location) => {
          saveLocation(store, location);
          navigate(`/settings/locations/${location.id}`, { replace: true });
        }}
      />
    </Page>
  );
};

const LocationDetail = () => {
  const store = useAppStore();
  const { id = "" } = useParams();
  const navigate = useNavigate();
  const [params, setParams] = useSearchParams();
  const tab = params.get("tab") ?? "configuration";
  const [reply, setReply] = useState<GetLocationResponse>();
  const [error, setError] = useState("");
  const [dirty, setDirty] = useState(false);
  const { ask: askAction, dialog: actionDialog } = useActionDialog();
  const request = useRef(0);
  const load = useCallback(async () => {
    const sequence = ++request.current;
    setError("");
    try {
      if (!/^[1-9]\d*$/.test(id)) throw new Error(t`Invalid Location`);
      const next = await locationCli.get({ id: BigInt(id) }).response;
      if (sequence !== request.current) return;
      if (!next.location) throw new Error(t`Location reply is missing`);
      setReply(next);
      setError("");
    } catch (error) {
      if (sequence === request.current) setError(errorMessage(error, t`Could not load location`));
    }
  }, [id]);
  useEffect(() => {
    const pending = request;
    setReply(undefined);
    setDirty(false);
    setError("");
    void load();
    return () => {
      pending.current++;
    };
  }, [load]);
  const source = reply?.location;
  const sourceName = source?.name ?? "";
  const failure = error && <Feedback action={<Button onClick={() => void load()}>{t`Retry`}</Button>}>{error}</Feedback>;
  if (!source) return <Page title={t`Location`}>{failure || <SettingsLoading loading />}</Page>;
  return (
    <Page
      fill
      title={source.name}
      actions={
        !reply?.accessibility ? (
          <Chip label={t`Not checked`} />
        ) : reply.accessibility.accessible ? (
          <Chip color="success" label={t`Available`} />
        ) : (
          <Chip color="error" label={t`Unavailable`} />
        )
      }
    >
      {failure}
      {reply?.accessibility?.error && <Feedback>{reply.accessibility.error}</Feedback>}
      <PageTabs value={tab} onChange={(_, value) => setParams({ tab: value })} aria-label={t`Location details`}>
        <Tab value="configuration" label={t`Configuration`} />
        <Tab value="files" label={t`Files`} />
      </PageTabs>
      <Box sx={{ flex: 1, minHeight: 0, overflowY: tab === "files" ? "hidden" : "auto" }}>
        {tab === "configuration" && (
          <Stack spacing={2}>
            <LocationForm
              key={String(source.revision)}
              source={source}
              onDirtyChange={setDirty}
              onCancel={() => navigate("/settings/locations")}
              onSaved={(location) => {
                saveLocation(store, location);
                // Keep the last availability until the re-read below replaces it.
                setReply((current) => GetLocationResponse.create({ ...current, location }));
                void load();
              }}
              additionalActions={(busy) => ({
                beforeCancel: (
                  <Button component={Link} to={`/scan?location=${source.id}`} disabled={busy}>
                    {t`Scan`}
                  </Button>
                ),
                afterCancel: (
                  <Button
                    color="error"
                    disabled={dirty || busy}
                    onClick={() =>
                      askAction({
                        title: t`Remove ${sourceName}?`,
                        confirmLabel: t`Remove`,
                        danger: true,
                        children: t`Removes the registration and original links. Disk files, Library organization, saved versions and archive copies are kept.`,
                        onConfirm: async () => {
                          await locationCli.delete({ dryrun: false, id: source.id }).response;
                          removeLocation(store, source.id);
                          navigate("/settings/locations");
                        },
                      })
                    }
                  >
                    {t`Remove location`}
                  </Button>
                ),
              })}
            />
            {dirty && (
              <Typography variant="caption" color="textSecondary">
                {t`Save or cancel your changes to remove this Location.`}
              </Typography>
            )}
          </Stack>
        )}
        {tab === "files" && (
          <Box sx={{ height: "100%", display: "flex", flexDirection: "column" }}>
            <LocationEntryBrowser source={source} fill />
          </Box>
        )}
      </Box>
      {actionDialog}
    </Page>
  );
};
