import { RoomData, UpdateResponse } from "../types/telemetry";
import { DeviceData } from "../components/deviceCard";

const API_URL = "http://127.0.0.1:8080";

interface LoginResponse {
  token: string;
}

// RU: Ответ эндпоинта телеметрии с комнатами и физическими устройствами
// EN: Telemetry endpoint response containing rooms and physical devices
export interface TelemetryResponse {
  rooms: RoomData[];
  devices?: DeviceData[];
}

/**
 * Formats the raw JWT string into a standard Bearer Authorization header value.
 */
function getAuthHeader(token: string): string {
  return token.startsWith("Bearer ") ? token : `Bearer ${token}`;
}

/**
 * Sends an authentication request to the backend identity provider.
 */
export async function loginRequest(
  username: string,
  password: string,
): Promise<LoginResponse> {
  const response = await fetch(`${API_URL}/login`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ username, password }),
  });

  if (!response.ok) {
    throw new Error("Invalid username or password");
  }

  return (await response.json()) as LoginResponse;
}

/**
 * Fetches the latest sensor telemetry (rooms and devices) from the backend.
 */
export async function fetchTelemetry(
  token: string,
): Promise<TelemetryResponse | RoomData[]> {
  const response = await fetch(`${API_URL}/telemetry`, {
    method: "GET",
    headers: {
      Authorization: getAuthHeader(token),
      "Content-Type": "application/json",
    },
  });

  if (response.status === 401) {
    throw new Error("Unauthorized");
  }
  if (!response.ok) {
    throw new Error("Server error while fetching telemetry");
  }

  return (await response.json()) as TelemetryResponse | RoomData[];
}

/**
 * Syncs the updated target climate temperature back to the backend.
 */
export async function updateTargetTemperatureRequest(
  roomId: number,
  targetTemperature: number,
  token: string,
): Promise<UpdateResponse> {
  const response = await fetch(`${API_URL}/rooms/${roomId}/target-temp`, {
    method: "POST",
    headers: {
      Authorization: getAuthHeader(token),
      "Content-Type": "application/json",
    },
    body: JSON.stringify({
      target_temperature: targetTemperature,
    }),
  });

  if (response.status === 401) {
    throw new Error("Unauthorized");
  }
  if (!response.ok) {
    throw new Error("Failed to update target temperature on the server");
  }

  return (await response.json()) as UpdateResponse;
}