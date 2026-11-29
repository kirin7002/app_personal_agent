package scheduler

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
)

const WeatherCallbackPath = "/internal/scheduled-weather"

func normalizeCity(value string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(value), "市"))
}

func (o Observation) freshFor(scheduled, now time.Time) bool {
	return !o.ObservedAt.IsZero() && !o.ObservedAt.Before(scheduled.Add(-30*time.Minute)) &&
		!o.ObservedAt.After(now.Add(2*time.Minute)) && !o.ObservedAt.Before(now.Add(-30*time.Minute))
}

// WeatherHandler accepts a result forwarded by the trusted Hermes adapter.
// An isolated run's assistant text never supplies a temperature.
func (s *Service) WeatherHandler(token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		session := r.Header.Get(contract.HermesSessionHeader)
		handle := r.Header.Get(contract.TurnHandleHeader)
		var callback struct {
			Area   string          `json:"area"`
			Result json.RawMessage `json:"result"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&callback); err != nil || decoder.Decode(new(any)) != io.EOF {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var id, planID, specJSON string
		var scheduled int64
		err := s.Store.db.QueryRowContext(r.Context(), `SELECT r.id, r.plan_id, r.scheduled_at, p.spec_json
			FROM scheduled_runs r JOIN scheduled_plans p ON p.id = r.plan_id
			WHERE r.weather_handle = ? AND r.status = ? AND p.status = ? AND p.revision = r.plan_revision`,
			handle, Running, Active).Scan(&id, &planID, &scheduled, &specJSON)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			w.WriteHeader(http.StatusNotFound)
			return
		case err != nil:
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if session != "scheduled-"+planID+"-"+id {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var spec Spec
		if err := json.Unmarshal([]byte(specJSON), &spec); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if spec.Condition == nil {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		city := normalizeCity(spec.Condition.City)
		obs, err := decodeWeather(callback.Result)
		if err != nil || normalizeCity(callback.Area) != city || normalizeCity(obs.City) != city ||
			!obs.freshFor(time.UnixMilli(scheduled), s.now()) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		_, err = s.Store.db.ExecContext(r.Context(), `UPDATE scheduled_runs SET temperature_c = ?, observed_at = ?
			WHERE id = ? AND status = ? AND observed_at IS NULL`, obs.TemperatureC, obs.ObservedAt.UnixMilli(), id, Running)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

var errWeather = errors.New("weather result has no unambiguous current Celsius observation")

func decodeWeather(raw json.RawMessage) (Observation, error) {
	var result struct {
		IsError    bool            `json:"isError"`
		Structured json.RawMessage `json:"structuredContent"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || result.IsError {
		return Observation{}, errWeather
	}
	if len(result.Structured) > 0 && string(result.Structured) != "null" {
		if observation, err := decodeObservation(result.Structured); err == nil {
			return observation, nil
		}
	}
	var observation *Observation
	for _, item := range result.Content {
		if item.Type != "text" {
			continue
		}
		parsed, err := decodeObservation(json.RawMessage(item.Text))
		if err != nil {
			continue
		}
		if observation != nil && (normalizeCity(parsed.City) != normalizeCity(observation.City) ||
			parsed.TemperatureC != observation.TemperatureC || !parsed.ObservedAt.Equal(observation.ObservedAt)) {
			return Observation{}, errWeather
		}
		observation = &parsed
	}
	if observation == nil {
		return Observation{}, errWeather
	}
	return *observation, nil
}

func decodeObservation(raw json.RawMessage) (Observation, error) {
	var p struct {
		City         string    `json:"city"`
		TemperatureC *float64  `json:"temperature_c"`
		ObservedAt   time.Time `json:"observed_at"`
		// Some providers nest the same fields under data.
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return Observation{}, errWeather
	}
	if len(p.Data) > 0 && p.City == "" && p.TemperatureC == nil {
		data := p.Data
		p.Data = nil
		if err := json.Unmarshal(data, &p); err != nil {
			return Observation{}, errWeather
		}
	}
	if p.TemperatureC == nil && p.ObservedAt.IsZero() {
		return decodeBailianObservation(raw)
	}
	if p.City == "" || p.TemperatureC == nil || p.ObservedAt.IsZero() ||
		math.IsNaN(*p.TemperatureC) || *p.TemperatureC < -90 || *p.TemperatureC > 65 {
		return Observation{}, errWeather
	}
	return Observation{City: p.City, TemperatureC: *p.TemperatureC, ObservedAt: p.ObservedAt}, nil
}

// The Bailian Weather MCP returns current and today as JSON strings inside
// its text result. The provider's city observations use China Standard Time.
func decodeBailianObservation(raw json.RawMessage) (Observation, error) {
	var response struct {
		City    string `json:"city"`
		Code    *int   `json:"code"`
		RetCode *int   `json:"ret_code"`
		Current string `json:"current"`
		Today   string `json:"today"`
	}
	if err := json.Unmarshal(raw, &response); err != nil ||
		response.City == "" || response.Code == nil || response.RetCode == nil ||
		*response.Code != 0 || *response.RetCode != 0 {
		return Observation{}, errWeather
	}
	var current struct {
		Temperature string `json:"temperature"`
		Time        string `json:"temperature_time"`
	}
	var today struct {
		Day string `json:"day"`
	}
	if json.Unmarshal([]byte(response.Current), &current) != nil ||
		json.Unmarshal([]byte(response.Today), &today) != nil {
		return Observation{}, errWeather
	}
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return Observation{}, errWeather
	}
	observed, err := time.ParseInLocation("20060102 15:04", today.Day+" "+current.Time, location)
	if err != nil {
		return Observation{}, errWeather
	}
	temperature, err := strconv.ParseFloat(current.Temperature, 64)
	if err != nil || math.IsNaN(temperature) || temperature < -90 || temperature > 65 {
		return Observation{}, errWeather
	}
	return Observation{City: response.City, TemperatureC: temperature, ObservedAt: observed}, nil
}
