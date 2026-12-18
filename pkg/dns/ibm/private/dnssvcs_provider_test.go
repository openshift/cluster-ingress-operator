package private

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/IBM/go-sdk-core/v5/core"
	"github.com/IBM/networking-go-sdk/dnssvcsv1"

	configv1 "github.com/openshift/api/config/v1"
	iov1 "github.com/openshift/api/operatoringress/v1"
	common "github.com/openshift/cluster-ingress-operator/pkg/dns/ibm"
	dnsclient "github.com/openshift/cluster-ingress-operator/pkg/dns/ibm/private/client"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/utils/pointer"
)

func Test_Delete_PaginatedUnrelatedRecords(t *testing.T) {
	for _, types := range []struct {
		requested iov1.DNSRecordType
		other     string
	}{
		{iov1.ARecordType, "TXT"},
		{iov1.ARecordType, "AAAA"},
		{iov1.ARecordType, "CNAME"},
		{iov1.CNAMERecordType, "TXT"},
		{iov1.CNAMERecordType, "AAAA"},
		{iov1.CNAMERecordType, "A"},
	} {
		for _, scenario := range []struct {
			name     string
			present  bool
			sameName bool
		}{
			{name: "different name, present", present: true},
			{name: "different name, already gone"},
			{name: "same name, present", present: true, sameName: true},
			{name: "same name, already gone", sameName: true},
		} {
			t.Run(string(types.requested)+"/"+types.other+"/"+scenario.name, func(t *testing.T) {
				dnsService, err := dnsclient.NewFake()
				require.NoError(t, err)
				provider := &Provider{dnsService: dnsService}
				record := &iov1.DNSRecord{Spec: iov1.DNSRecordSpec{
					DNSName: "app.example.com.", RecordType: types.requested, Targets: []string{"192.0.2.1"},
				}}
				matching := dnssvcsv1.ResourceRecord{
					ID: pointer.String("matching"), Name: pointer.String("app.example.com"),
					Type: pointer.String(string(types.requested)), Rdata: map[string]interface{}{"ip": "192.0.2.1"},
				}
				if types.requested == iov1.CNAMERecordType {
					matching.Rdata = map[string]interface{}{"cname": "192.0.2.1"}
				}
				otherData := map[string]interface{}{"text": "keep"}
				switch types.other {
				case "A":
					otherData = map[string]interface{}{"ip": "192.0.2.1"}
				case "AAAA":
					otherData = map[string]interface{}{"ip": "2001:db8::1"}
				case "CNAME":
					otherData = map[string]interface{}{"cname": "192.0.2.1"}
				}
				other := dnssvcsv1.ResourceRecord{
					ID: pointer.String("other"), Name: pointer.String("other.example.com"),
					Type: pointer.String(types.other), Rdata: otherData,
				}
				if scenario.sameName {
					other.Name = matching.Name
				}
				var firstPage []dnssvcsv1.ResourceRecord
				if scenario.present {
					firstPage = []dnssvcsv1.ResourceRecord{matching}
				}
				next := "https://api.dns-svcs.example.com/resource_records?offset=1&limit=200"
				for _, records := range [][]dnssvcsv1.ResourceRecord{firstPage, nil} {
					dnsService.ListResourceRecordsPages = append(dnsService.ListResourceRecordsPages,
						dnsclient.ListAllDnsRecordsInputOutput{OutputResult: &dnssvcsv1.ListResourceRecords{
							ResourceRecords: records, Next: &dnssvcsv1.NextHref{Href: &next},
						}},
						dnsclient.ListAllDnsRecordsInputOutput{OutputResult: &dnssvcsv1.ListResourceRecords{
							ResourceRecords: []dnssvcsv1.ResourceRecord{other},
						}})
				}
				dnsService.DeleteDnsRecordInputOutput = dnsclient.DeleteDnsRecordInputOutput{
					InputId: "matching", OutputResponse: &core.DetailedResponse{StatusCode: http.StatusNoContent},
				}
				err = provider.Delete(record, configv1.DNSZone{ID: "zone"})
				require.NoError(t, err)
				if scenario.present {
					assert.Equal(t, map[string]string{"matching": "DELETE"}, dnsService.CallHistory)
				} else {
					assert.Empty(t, dnsService.CallHistory)
				}
				dnsService.ClearCallHistory()
				require.NoError(t, provider.Delete(record, configv1.DNSZone{ID: "zone"}))
				assert.Empty(t, dnsService.CallHistory, "repeated deletion must leave unrelated records alone")
			})
		}
	}
}

func Test_Delete_UnsupportedRequestedTypes(t *testing.T) {
	for _, recordType := range []iov1.DNSRecordType{iov1.AAAARecordType, "TXT"} {
		for _, testCase := range []struct {
			name       string
			present    bool
			listError  error
			statusCode int
			wantError  string
		}{
			{name: "already absent"},
			{name: "matching unsupported record", present: true, wantError: "delete: resource data has record with unknown type: " + string(recordType)},
			{name: "zone not found", listError: errors.New("zone missing"), statusCode: http.StatusNotFound},
			{name: "listing failed", listError: errors.New("listing unavailable"), statusCode: http.StatusServiceUnavailable, wantError: "delete: failed to list the dns record: listing unavailable"},
		} {
			t.Run(fmt.Sprintf("%s/%s", recordType, testCase.name), func(t *testing.T) {
				dnsService, err := dnsclient.NewFake()
				require.NoError(t, err)
				response := &dnssvcsv1.ListResourceRecords{}
				if testCase.present {
					response.ResourceRecords = []dnssvcsv1.ResourceRecord{{
						ID: pointer.String("matching"), Name: pointer.String("app.example.com"),
						Type: pointer.String(string(recordType)), Rdata: map[string]interface{}{"ip": "2001:db8::1"},
					}}
				}
				dnsService.ListAllDnsRecordsInputOutput = dnsclient.ListAllDnsRecordsInputOutput{
					OutputResult: response, OutputError: testCase.listError,
					OutputResponse: &core.DetailedResponse{StatusCode: testCase.statusCode},
				}
				provider := &Provider{dnsService: dnsService}
				record := &iov1.DNSRecord{Spec: iov1.DNSRecordSpec{DNSName: "app.example.com.", RecordType: recordType, Targets: []string{"2001:db8::1"}}}
				err = provider.Delete(record, configv1.DNSZone{ID: "zone"})
				if testCase.wantError != "" {
					require.EqualError(t, err, testCase.wantError)
				} else {
					require.NoError(t, err)
					require.NoError(t, provider.Delete(record, configv1.DNSZone{ID: "zone"}))
				}
				assert.Empty(t, dnsService.CallHistory)
			})
		}
	}
}

func Test_Delete(t *testing.T) {
	zone := configv1.DNSZone{
		ID: "zoneID",
	}

	dnsService, err := dnsclient.NewFake()
	if err != nil {
		t.Fatalf("failed to create fakeClient: %v", err)
	}

	provider := &Provider{}
	provider.dnsService = dnsService

	testCases := []struct {
		desc                         string
		recordedCall                 string
		DNSName                      string
		target                       string
		recordType                   iov1.DNSRecordType
		listAllDnsRecordsInputOutput dnsclient.ListAllDnsRecordsInputOutput
		deleteDnsRecordInputOutput   dnsclient.DeleteDnsRecordInputOutput
		expectErrorContains          string
	}{
		{
			desc:    "matching record has malformed data",
			DNSName: "testDelete",
			target:  "11.22.33.44",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputResult: &dnssvcsv1.ListResourceRecords{ResourceRecords: []dnssvcsv1.ResourceRecord{{
					ID: pointer.String("testDelete"), Name: pointer.String("testDelete"), Type: pointer.String("A"),
				}}},
			},
			expectErrorContains: "delete: failed to get resource data",
		},
		{
			desc:    "matching record has malformed target",
			DNSName: "testDelete",
			target:  "11.22.33.44",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputResult: &dnssvcsv1.ListResourceRecords{ResourceRecords: []dnssvcsv1.ResourceRecord{{
					ID: pointer.String("testDelete"), Name: pointer.String("testDelete"), Type: pointer.String("A"), Rdata: map[string]interface{}{"ip": 42},
				}}},
			},
			expectErrorContains: "unknown rData ip type",
		},
		{
			desc:         "delete happy path A record type",
			recordedCall: "DELETE",
			DNSName:      "testDelete",
			target:       "11.22.33.44",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
				OutputResult: &dnssvcsv1.ListResourceRecords{
					ResourceRecords: []dnssvcsv1.ResourceRecord{{
						ID:    pointer.String("testDelete"),
						Name:  pointer.String("testDelete"),
						Rdata: map[string]interface{}{"ip": "11.22.33.44"},
						Type:  pointer.String(string(iov1.ARecordType)),
					}},
				},
			},
			deleteDnsRecordInputOutput: dnsclient.DeleteDnsRecordInputOutput{
				InputId:        "testDelete",
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
			},
		},
		{
			desc:         "delete happy path CNAME record type",
			recordType:   iov1.CNAMERecordType,
			recordedCall: "DELETE",
			DNSName:      "testDelete",
			target:       "example.com",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
				OutputResult: &dnssvcsv1.ListResourceRecords{
					ResourceRecords: []dnssvcsv1.ResourceRecord{{
						ID:    pointer.String("testDelete"),
						Name:  pointer.String("testDelete"),
						Rdata: map[string]interface{}{"cname": "example.com"},
						Type:  pointer.String(string(iov1.CNAMERecordType)),
					}},
				},
			},
			deleteDnsRecordInputOutput: dnsclient.DeleteDnsRecordInputOutput{
				InputId:        "testDelete",
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
			},
		},
		{
			desc:    "list failure with 404",
			DNSName: "testDelete",
			target:  "11.22.33.44",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    errors.New("error in ListAllDnsRecords"),
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusNotFound},
				OutputResult: &dnssvcsv1.ListResourceRecords{
					ResourceRecords: []dnssvcsv1.ResourceRecord{},
				},
			},
		},
		{
			desc:    "list failure (fake timeout)",
			DNSName: "testDelete",
			target:  "11.22.33.44",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    errors.New("error in ListAllDnsRecords"),
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusRequestTimeout},
			},
			expectErrorContains: "error in ListAllDnsRecords",
		},
		{
			desc:    "list success but missing ID",
			DNSName: "testList",
			target:  "11.22.33.44",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
				OutputResult: &dnssvcsv1.ListResourceRecords{
					ResourceRecords: []dnssvcsv1.ResourceRecord{{
						Name:  pointer.String("testList"),
						Rdata: map[string]interface{}{"ip": "11.22.33.44"},
						Type:  pointer.String(string(iov1.ARecordType)),
					}},
				},
			},
			expectErrorContains: "delete: record id is nil",
		},
		{
			desc:         "delete failure with 404 (record disappears)",
			recordedCall: "DELETE",
			DNSName:      "testDelete",
			target:       "11.22.33.44",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
				OutputResult: &dnssvcsv1.ListResourceRecords{
					ResourceRecords: []dnssvcsv1.ResourceRecord{{
						ID:    pointer.String("testDelete"),
						Name:  pointer.String("testDelete"),
						Rdata: map[string]interface{}{"ip": "11.22.33.44"},
						Type:  pointer.String(string(iov1.ARecordType)),
					}},
				},
			},
			deleteDnsRecordInputOutput: dnsclient.DeleteDnsRecordInputOutput{
				InputId:        "testDelete",
				OutputError:    errors.New("error in DeleteDnsRecord"),
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusNotFound},
			},
		},
		{
			desc:         "delete failure (fake timeout)",
			recordedCall: "DELETE",
			DNSName:      "testDelete",
			target:       "11.22.33.44",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
				OutputResult: &dnssvcsv1.ListResourceRecords{
					ResourceRecords: []dnssvcsv1.ResourceRecord{{
						ID:    pointer.String("testDelete"),
						Name:  pointer.String("testDelete"),
						Rdata: map[string]interface{}{"ip": "11.22.33.44"},
						Type:  pointer.String(string(iov1.ARecordType)),
					}},
				},
			},
			deleteDnsRecordInputOutput: dnsclient.DeleteDnsRecordInputOutput{
				InputId:        "testDelete",
				OutputError:    errors.New("error in DeleteDnsRecord"),
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusRequestTimeout},
			},
			expectErrorContains: "error in DeleteDnsRecord",
		},
		{
			desc:    "list success but mismatching target",
			DNSName: "testDelete",
			target:  "11.22.33.44",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
				OutputResult: &dnssvcsv1.ListResourceRecords{
					ResourceRecords: []dnssvcsv1.ResourceRecord{{
						ID:    pointer.String("testDelete"),
						Name:  pointer.String("testDelete"),
						Rdata: map[string]interface{}{"ip": "22.33.44.55"},
						Type:  pointer.String(string(iov1.ARecordType)),
					}},
				},
			},
		},
		{
			desc:    "list success but record type is nil",
			DNSName: "testDelete",
			target:  "11.22.33.44",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
				OutputResult: &dnssvcsv1.ListResourceRecords{
					ResourceRecords: []dnssvcsv1.ResourceRecord{{
						ID:    pointer.String("testDelete"),
						Name:  pointer.String("testDelete"),
						Rdata: map[string]interface{}{"ip": "11.22.33.44"},
					}},
				},
			},
			expectErrorContains: "delete: failed to get resource type, resourceRecord.Type is nil",
		},
		{
			desc:    "list success but nil results",
			DNSName: "testDelete",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
			},
			expectErrorContains: "delete: ListResourceRecords returned nil as result",
		},
		{
			desc:    "list success but nil dns record list",
			DNSName: "testDelete",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
				OutputResult:   &dnssvcsv1.ListResourceRecords{},
			},
		},
		{
			desc:    "list failure and nil response",
			DNSName: "testList",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    errors.New("error in ListAllDnsRecords"),
				OutputResponse: nil,
				OutputResult:   &dnssvcsv1.ListResourceRecords{},
			},
			expectErrorContains: "delete: failed to list the dns record: error in ListAllDnsRecords",
		},
		{
			desc:                "empty DNSName",
			DNSName:             "",
			target:              "",
			recordedCall:        "",
			expectErrorContains: "invalid dns input data",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			dnsService.ClearCallHistory()

			record := iov1.DNSRecord{
				Spec: iov1.DNSRecordSpec{
					DNSName:    tc.DNSName,
					RecordType: iov1.ARecordType,
					Targets:    []string{tc.target},
					RecordTTL:  120,
				},
			}
			if tc.recordType != "" {
				record.Spec.RecordType = tc.recordType
			}

			dnsService.ListAllDnsRecordsInputOutput = tc.listAllDnsRecordsInputOutput

			dnsService.DeleteDnsRecordInputOutput = tc.deleteDnsRecordInputOutput

			err = provider.Delete(&record, zone)

			if len(tc.expectErrorContains) != 0 && !strings.Contains(err.Error(), tc.expectErrorContains) {
				t.Errorf("expected message to include %q, got %q", tc.expectErrorContains, err.Error())
			}

			if len(tc.expectErrorContains) == 0 {
				assert.NoError(t, err, "unexpected error")
			}

			recordedCall, _ := dnsService.RecordedCall(record.Spec.DNSName)

			if recordedCall != tc.recordedCall {
				t.Errorf("expected the dns client %q func to be called, but found %q instead", tc.recordedCall, recordedCall)
			}
		})
	}
}

type createOrUpdateRecordingClient struct {
	*dnsclient.FakeDnsClient
	creates []*dnssvcsv1.CreateResourceRecordOptions
	updates []*dnssvcsv1.UpdateResourceRecordOptions
	offsets []int64
}

func (recorder *createOrUpdateRecordingClient) ListResourceRecords(options *dnssvcsv1.ListResourceRecordsOptions) (*dnssvcsv1.ListResourceRecords, *core.DetailedResponse, error) {
	recorder.offsets = append(recorder.offsets, *options.Offset)
	return recorder.FakeDnsClient.ListResourceRecords(options)
}

func (recorder *createOrUpdateRecordingClient) CreateResourceRecord(options *dnssvcsv1.CreateResourceRecordOptions) (*dnssvcsv1.ResourceRecord, *core.DetailedResponse, error) {
	recorder.creates = append(recorder.creates, options)
	return recorder.FakeDnsClient.CreateResourceRecord(options)
}

func (recorder *createOrUpdateRecordingClient) UpdateResourceRecord(options *dnssvcsv1.UpdateResourceRecordOptions) (*dnssvcsv1.ResourceRecord, *core.DetailedResponse, error) {
	recorder.updates = append(recorder.updates, options)
	return recorder.FakeDnsClient.UpdateResourceRecord(options)
}

func (recorder *createOrUpdateRecordingClient) NewResourceRecordInputRdataRdataARecord(target string) (*dnssvcsv1.ResourceRecordInputRdataRdataARecord, error) {
	return new(dnssvcsv1.DnsSvcsV1).NewResourceRecordInputRdataRdataARecord(target)
}

func (recorder *createOrUpdateRecordingClient) NewResourceRecordInputRdataRdataCnameRecord(target string) (*dnssvcsv1.ResourceRecordInputRdataRdataCnameRecord, error) {
	return new(dnssvcsv1.DnsSvcsV1).NewResourceRecordInputRdataRdataCnameRecord(target)
}

func Test_createOrUpdateDNSRecord_PaginatedOtherTypes(t *testing.T) {
	for _, recordTypes := range []struct {
		requested iov1.DNSRecordType
		other     string
		missingID bool
	}{
		{iov1.ARecordType, "AAAA", false}, {iov1.ARecordType, "TXT", false}, {iov1.ARecordType, "CNAME", false},
		{iov1.CNAMERecordType, "AAAA", false}, {iov1.CNAMERecordType, "TXT", false}, {iov1.CNAMERecordType, "A", false},
		{iov1.ARecordType, "AAAA", true}, {iov1.CNAMERecordType, "AAAA", true},
	} {
		for _, update := range []bool{false, true} {
			for _, ttl := range []int64{300, 0} {
				t.Run(fmt.Sprintf("%s/%s/missingID=%t/update=%t/ttl=%d", recordTypes.requested, recordTypes.other, recordTypes.missingID, update, ttl), func(t *testing.T) {
					fakeClient, err := dnsclient.NewFake()
					require.NoError(t, err)
					dnsService := &createOrUpdateRecordingClient{FakeDnsClient: fakeClient}
					provider := &Provider{dnsService: dnsService}
					first := dnssvcsv1.ResourceRecord{ID: pointer.String("matching"), Name: pointer.String("app.example.com"), Type: pointer.String(string(recordTypes.requested))}
					if !update {
						first.Name = pointer.String("unrelated.example.com")
					}
					other := dnssvcsv1.ResourceRecord{ID: pointer.String("other"), Name: pointer.String("app.example.com"), Type: pointer.String(recordTypes.other)}
					if recordTypes.missingID {
						other.ID = nil
					}
					next := "https://api.dns-svcs.example.com/resource_records?offset=1&limit=200"
					dnsService.ListResourceRecordsPages = []dnsclient.ListAllDnsRecordsInputOutput{
						{OutputResult: &dnssvcsv1.ListResourceRecords{ResourceRecords: []dnssvcsv1.ResourceRecord{first}, Next: &dnssvcsv1.NextHref{Href: &next}}},
						{OutputResult: &dnssvcsv1.ListResourceRecords{ResourceRecords: []dnssvcsv1.ResourceRecord{other}}},
					}
					dnsService.CreateDnsRecordInputOutput.InputId = "app.example.com"
					dnsService.UpdateDnsRecordInputOutput.InputId = "matching"
					target := "192.0.2.2"
					if recordTypes.requested == iov1.CNAMERecordType {
						target = "new.example.com"
					}
					record := &iov1.DNSRecord{Spec: iov1.DNSRecordSpec{DNSName: "app.example.com.", RecordType: recordTypes.requested, Targets: []string{target}, RecordTTL: ttl}}
					require.NoError(t, provider.Ensure(record, configv1.DNSZone{ID: "zone"}))
					assert.Equal(t, []int64{0, 1}, dnsService.offsets)
					expectedTTL := ttl
					if ttl == 0 {
						expectedTTL = 120
					}
					if update {
						assert.Empty(t, dnsService.creates)
						require.Len(t, dnsService.updates, 1)
						options := dnsService.updates[0]
						assert.Equal(t, pointer.String("matching"), options.RecordID)
						assert.Equal(t, pointer.String("app.example.com"), options.Name)
						assert.Equal(t, pointer.Int64(expectedTTL), options.TTL)
						if recordTypes.requested == iov1.ARecordType {
							assert.Equal(t, &dnssvcsv1.ResourceRecordUpdateInputRdataRdataARecord{Ip: &target}, options.Rdata)
						} else {
							assert.Equal(t, &dnssvcsv1.ResourceRecordUpdateInputRdataRdataCnameRecord{Cname: &target}, options.Rdata)
						}
						assert.Equal(t, map[string]string{"matching": "PUT"}, dnsService.CallHistory)
					} else {
						assert.Empty(t, dnsService.updates)
						require.Len(t, dnsService.creates, 1)
						options := dnsService.creates[0]
						assert.Equal(t, pointer.String("app.example.com"), options.Name)
						assert.Equal(t, pointer.String(string(recordTypes.requested)), options.Type)
						assert.Equal(t, pointer.Int64(expectedTTL), options.TTL)
						if recordTypes.requested == iov1.ARecordType {
							assert.Equal(t, &dnssvcsv1.ResourceRecordInputRdataRdataARecord{Ip: &target}, options.Rdata)
						} else {
							assert.Equal(t, &dnssvcsv1.ResourceRecordInputRdataRdataCnameRecord{Cname: &target}, options.Rdata)
						}
						assert.Equal(t, map[string]string{"app.example.com": "CREATE"}, dnsService.CallHistory)
					}
				})
			}
		}
	}
}

func Test_createOrUpdateDNSRecord(t *testing.T) {
	zone := configv1.DNSZone{
		ID: "zoneID",
	}

	dnsService, err := dnsclient.NewFake()
	if err != nil {
		t.Fatalf("failed to create fakeClient: %v", err)
	}

	provider := &Provider{}
	provider.dnsService = dnsService

	testCases := []struct {
		desc                         string
		DNSName                      string
		target                       string
		recordType                   iov1.DNSRecordType
		recordedCall                 string
		listAllDnsRecordsInputOutput dnsclient.ListAllDnsRecordsInputOutput
		updateDnsRecordInputOutput   dnsclient.UpdateDnsRecordInputOutput
		createDnsRecordInputOutput   dnsclient.CreateDnsRecordInputOutput
		expectErrorContains          string
	}{
		{
			desc:         "update happy path A record type",
			DNSName:      "testUpdate",
			target:       "11.22.33.44",
			recordedCall: "PUT",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
				OutputResult: &dnssvcsv1.ListResourceRecords{
					ResourceRecords: []dnssvcsv1.ResourceRecord{{
						ID:    pointer.String("testUpdate"),
						Name:  pointer.String("testUpdate"),
						Rdata: map[string]interface{}{"ip": "11.22.33.44"},
						Type:  pointer.String(string(iov1.ARecordType)),
					}},
				},
			},
			updateDnsRecordInputOutput: dnsclient.UpdateDnsRecordInputOutput{
				InputId:        "testUpdate",
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
			},
		},
		{
			desc:         "update happy path CNAME record type",
			recordType:   iov1.CNAMERecordType,
			DNSName:      "testUpdate",
			target:       "example.com",
			recordedCall: "PUT",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
				OutputResult: &dnssvcsv1.ListResourceRecords{
					ResourceRecords: []dnssvcsv1.ResourceRecord{{
						ID:    pointer.String("testUpdate"),
						Name:  pointer.String("testUpdate"),
						Rdata: map[string]interface{}{"cname": "example.com"},
						Type:  pointer.String(string(iov1.CNAMERecordType)),
					}},
				},
			},
			updateDnsRecordInputOutput: dnsclient.UpdateDnsRecordInputOutput{
				InputId:        "testUpdate",
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
			},
		},
		{
			desc:         "list failure with 404",
			DNSName:      "testCreate",
			target:       "11.22.33.44",
			recordedCall: "CREATE",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    errors.New("error in ListAllDnsRecords"),
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusNotFound},
				OutputResult:   &dnssvcsv1.ListResourceRecords{},
			},
			createDnsRecordInputOutput: dnsclient.CreateDnsRecordInputOutput{
				InputId:     "testCreate",
				OutputError: nil,
				OutputResponse: &core.DetailedResponse{
					StatusCode: http.StatusOK,
				},
			},
		},
		{
			desc:    "list failure (fake timeout)",
			DNSName: "testUpdate",
			target:  "11.22.33.44",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    errors.New("error in ListAllDnsRecords"),
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusRequestTimeout},
			},
			expectErrorContains: "error in ListAllDnsRecords",
		},
		{
			desc:    "list success but missing ID",
			DNSName: "testList",
			target:  "11.22.33.44",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusRequestTimeout},
				OutputResult: &dnssvcsv1.ListResourceRecords{
					ResourceRecords: []dnssvcsv1.ResourceRecord{{
						Name:  pointer.String("testList"),
						Rdata: map[string]interface{}{"ip": "11.22.33.44"},
						Type:  pointer.String(string(iov1.ARecordType)),
					}},
				},
			},
			expectErrorContains: "createOrUpdateDNSRecord: record id is nil",
		},
		{
			desc:         "update error",
			DNSName:      "testUpdate",
			target:       "11.22.33.44",
			recordedCall: "PUT",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
				OutputResult: &dnssvcsv1.ListResourceRecords{
					ResourceRecords: []dnssvcsv1.ResourceRecord{{
						ID:    pointer.String("testUpdate"),
						Name:  pointer.String("testUpdate"),
						Rdata: map[string]interface{}{"ip": "11.22.33.44"},
						Type:  pointer.String(string(iov1.ARecordType)),
					}},
				},
			},
			updateDnsRecordInputOutput: dnsclient.UpdateDnsRecordInputOutput{
				InputId:        "testUpdate",
				OutputError:    errors.New("error in UpdateDnsRecord"),
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusRequestTimeout},
			},
			expectErrorContains: "error in UpdateDnsRecord",
		},
		{
			desc:         "create happy path",
			DNSName:      "testCreate",
			target:       "11.22.33.44",
			recordedCall: "CREATE",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
				OutputResult:   &dnssvcsv1.ListResourceRecords{},
			},
			createDnsRecordInputOutput: dnsclient.CreateDnsRecordInputOutput{
				InputId:        "testCreate",
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
			},
		},
		{
			desc:         "create error",
			DNSName:      "testCreate",
			recordedCall: "CREATE",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
				OutputResult:   &dnssvcsv1.ListResourceRecords{},
			},
			createDnsRecordInputOutput: dnsclient.CreateDnsRecordInputOutput{
				InputId:        "testCreate",
				OutputError:    errors.New("error in CreateDnsRecord"),
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusRequestTimeout},
			},
			expectErrorContains: "error in CreateDnsRecord",
		},
		{
			desc:    "list success but record type is nil",
			DNSName: "testList",
			target:  "11.22.33.44",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
				OutputResult: &dnssvcsv1.ListResourceRecords{
					ResourceRecords: []dnssvcsv1.ResourceRecord{{
						ID:    pointer.String("testList"),
						Name:  pointer.String("testList"),
						Rdata: map[string]interface{}{"ip": "11.22.33.44"},
					}},
				},
			},
			expectErrorContains: "createOrUpdateDNSRecord: failed to get resource type, resourceRecord.Type is nil",
		},
		{
			desc:    "list success but nil results",
			DNSName: "testList",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
			},
			expectErrorContains: "createOrUpdateDNSRecord: ListResourceRecords returned nil as result",
		},
		{
			desc:         "list success but empty target",
			DNSName:      "testCreate",
			recordedCall: "CREATE",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
				OutputResult:   &dnssvcsv1.ListResourceRecords{},
			},
			createDnsRecordInputOutput: dnsclient.CreateDnsRecordInputOutput{
				InputId:        "testCreate",
				OutputError:    nil,
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
			},
		},
		{
			desc:    "list failure and nil response",
			DNSName: "testList",
			listAllDnsRecordsInputOutput: dnsclient.ListAllDnsRecordsInputOutput{
				OutputError:    errors.New("error in ListAllDnsRecords"),
				OutputResponse: nil,
				OutputResult:   &dnssvcsv1.ListResourceRecords{},
			},
			expectErrorContains: "createOrUpdateDNSRecord: failed to list the dns record: error in ListAllDnsRecords",
		},
		{
			desc:                "empty DNSName",
			DNSName:             "",
			target:              "11.22.33.44",
			recordedCall:        "",
			expectErrorContains: "invalid dns input data",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			dnsService.ClearCallHistory()

			record := iov1.DNSRecord{
				Spec: iov1.DNSRecordSpec{
					DNSName:    tc.DNSName,
					RecordType: iov1.ARecordType,
					Targets:    []string{tc.target},
					RecordTTL:  120,
				},
			}

			dnsService.ListAllDnsRecordsInputOutput = tc.listAllDnsRecordsInputOutput
			dnsService.UpdateDnsRecordInputOutput = tc.updateDnsRecordInputOutput
			dnsService.CreateDnsRecordInputOutput = tc.createDnsRecordInputOutput
			if tc.recordType != "" {
				record.Spec.RecordType = tc.recordType
			}

			err = provider.createOrUpdateDNSRecord(&record, zone)

			if len(tc.expectErrorContains) != 0 && !strings.Contains(err.Error(), tc.expectErrorContains) {
				t.Errorf("expected message to include %q, got %q", tc.expectErrorContains, err.Error())
			}

			if len(tc.expectErrorContains) == 0 {
				assert.NoError(t, err, "unexpected error")
			}

			recordedCall, _ := dnsService.RecordedCall(record.Spec.DNSName)

			if recordedCall != tc.recordedCall {
				t.Errorf("expected the dns client %q func to be called, but found %q instead", tc.recordedCall, recordedCall)
			}
		})
	}
}

func Test_listAllResourceRecords(t *testing.T) {
	t.Run("single page", func(t *testing.T) {
		dnsService, err := dnsclient.NewFake()
		if err != nil {
			t.Fatalf("failed to create fakeClient: %v", err)
		}
		provider := &Provider{
			dnsService: dnsService,
			config:     common.Config{InstanceID: "test-instance"},
		}
		totalCount := int64(3)
		dnsService.ListAllDnsRecordsInputOutput = dnsclient.ListAllDnsRecordsInputOutput{
			OutputError:    nil,
			OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
			OutputResult: &dnssvcsv1.ListResourceRecords{
				TotalCount: &totalCount,
				ResourceRecords: []dnssvcsv1.ResourceRecord{
					{ID: pointer.String("rec-1"), Name: pointer.String("a.example.com"), Type: pointer.String("A")},
					{ID: pointer.String("rec-2"), Name: pointer.String("b.example.com"), Type: pointer.String("A")},
					{ID: pointer.String("rec-3"), Name: pointer.String("c.example.com"), Type: pointer.String("A")},
				},
			},
		}
		records, err := provider.listAllResourceRecords("test-zone")
		assert.NoError(t, err)
		assert.Len(t, records, 3)
	})

	t.Run("multiple pages", func(t *testing.T) {
		dnsService, err := dnsclient.NewFake()
		if err != nil {
			t.Fatalf("failed to create fakeClient: %v", err)
		}
		provider := &Provider{
			dnsService: dnsService,
			config:     common.Config{InstanceID: "test-instance"},
		}
		totalCount := int64(5)
		nextHref := "https://api.dns-svcs.example.com/v1/instances/test-instance/dnszones/test-zone/resource_records?offset=3&limit=200"
		// Configure two pages: page 1 has 3 records with a Next
		// pointer, page 2 has 2 records with no Next (last page).
		dnsService.ListResourceRecordsPages = []dnsclient.ListAllDnsRecordsInputOutput{
			{
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
				OutputResult: &dnssvcsv1.ListResourceRecords{
					TotalCount: &totalCount,
					Next:       &dnssvcsv1.NextHref{Href: &nextHref},
					ResourceRecords: []dnssvcsv1.ResourceRecord{
						{ID: pointer.String("rec-1"), Name: pointer.String("a.example.com"), Type: pointer.String("A")},
						{ID: pointer.String("rec-2"), Name: pointer.String("b.example.com"), Type: pointer.String("A")},
						{ID: pointer.String("rec-3"), Name: pointer.String("c.example.com"), Type: pointer.String("A")},
					},
				},
			},
			{
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
				OutputResult: &dnssvcsv1.ListResourceRecords{
					TotalCount: &totalCount,
					ResourceRecords: []dnssvcsv1.ResourceRecord{
						{ID: pointer.String("rec-4"), Name: pointer.String("d.example.com"), Type: pointer.String("A")},
						{ID: pointer.String("rec-5"), Name: pointer.String("e.example.com"), Type: pointer.String("A")},
					},
				},
			},
		}

		records, err := provider.listAllResourceRecords("test-zone")
		assert.NoError(t, err)
		assert.Len(t, records, 5, "expected all records from both pages")
		assert.Equal(t, "rec-1", *records[0].ID)
		assert.Equal(t, "rec-5", *records[4].ID)
	})

	t.Run("non-advancing offset returns error", func(t *testing.T) {
		dnsService, err := dnsclient.NewFake()
		if err != nil {
			t.Fatalf("failed to create fakeClient: %v", err)
		}
		provider := &Provider{
			dnsService: dnsService,
			config:     common.Config{InstanceID: "test-instance"},
		}
		totalCount := int64(2)
		// Return a page whose Next offset does not advance
		// (same offset=0). The loop must return an error
		// instead of silently returning partial records.
		staleHref := "https://api.dns-svcs.example.com/v1/instances/test-instance/dnszones/test-zone/resource_records?offset=0&limit=200"
		dnsService.ListResourceRecordsPages = []dnsclient.ListAllDnsRecordsInputOutput{
			{
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusOK},
				OutputResult: &dnssvcsv1.ListResourceRecords{
					TotalCount: &totalCount,
					Next:       &dnssvcsv1.NextHref{Href: &staleHref},
					ResourceRecords: []dnssvcsv1.ResourceRecord{
						{ID: pointer.String("rec-1"), Name: pointer.String("a.example.com"), Type: pointer.String("A")},
						{ID: pointer.String("rec-2"), Name: pointer.String("b.example.com"), Type: pointer.String("A")},
					},
				},
			},
		}
		_, err = provider.listAllResourceRecords("test-zone")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "pagination offset did not advance")
	})

	t.Run("404 returns collected records", func(t *testing.T) {
		dnsService, err := dnsclient.NewFake()
		if err != nil {
			t.Fatalf("failed to create fakeClient: %v", err)
		}
		provider := &Provider{
			dnsService: dnsService,
			config:     common.Config{InstanceID: "test-instance"},
		}
		// Return a 404 with a nil result on the first page.
		// The function should return an empty slice, not an error.
		dnsService.ListResourceRecordsPages = []dnsclient.ListAllDnsRecordsInputOutput{
			{
				OutputError:    fmt.Errorf("not found"),
				OutputResponse: &core.DetailedResponse{StatusCode: http.StatusNotFound},
				OutputResult:   nil,
			},
		}
		records, err := provider.listAllResourceRecords("test-zone")
		assert.NoError(t, err)
		assert.Empty(t, records,
			"404 should return empty records, not an error")
	})
}
